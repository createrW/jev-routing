package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
)

// DriftReport 是漂移校验结果（KTD22）。
type DriftReport struct {
	Accounts     int      `json:"accounts"`
	Reservations int      `json:"reservations"`
	Entries      int      `json:"entries"`
	Drifts       []string `json:"drifts"`
}

// OK 报告是否零漂移。
func (r DriftReport) OK() bool { return len(r.Drifts) == 0 }

// openStates 是仍冻结完整预留额的状态。
var openStates = map[string]bool{StateHeld: true, StateUsageUnknown: true}

// unchargedStates 是不允许出现任何计费分录（settle、provisional、adjust、overrun）的状态。
var unchargedStates = map[string]bool{StateHeld: true, StateReleased: true, StateUsageUnknown: true}

// Verify 在一个只读快照内校验：
//  1. 每个账户的 held/settled/excess 等于其分录增量之和；
//  2. 每个账户的 held 等于所有未结 reservation（held、usage_unknown）在该账户上的 W 之和；
//  3. 不变量 settled − excess + held ≤ limit；
//  4. 每个 reservation 在其账户上的 hold 净额：未结时等于 W，已结时为 0；settled 状态的结算分录合计等于 settled_micros，
//     overrun 等于 max(0, settled − W)，reported attempt 的费用合计等于 settled_micros；其他 L1 状态没有结算或 overrun 分录；
//  5. reservation 引用的账户都存在，且它的分录不落在其账户列表之外。
func (l *Ledger) Verify(ctx context.Context) (DriftReport, error) {
	var rep DriftReport
	err := l.st.ReadTx(ctx, func(tx *sql.Tx) error {
		drift := func(format string, args ...any) { rep.Drifts = append(rep.Drifts, fmt.Sprintf(format, args...)) }

		type sums struct{ held, settled, excess int64 }
		entrySums := map[string]sums{}
		rows, err := tx.QueryContext(ctx, `SELECT account_id, sum(held_delta_micros), sum(settled_delta_micros), sum(excess_delta_micros), count(*)
			FROM ledger_entries GROUP BY account_id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var s sums
			var n int
			if err := rows.Scan(&id, &s.held, &s.settled, &s.excess, &n); err != nil {
				rows.Close()
				return err
			}
			entrySums[id] = s
			rep.Entries += n
		}
		rows.Close()

		openHeld := map[string]int64{}
		type resInfo struct {
			state    string
			reserve  int64
			settled  int64
			accounts []string
		}
		reservations := map[string]resInfo{}
		rows, err = tx.QueryContext(ctx, `SELECT id, state, reserve_micros, settled_micros, accounts_json FROM reservations`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, acct string
			var ri resInfo
			if err := rows.Scan(&id, &ri.state, &ri.reserve, &ri.settled, &acct); err != nil {
				rows.Close()
				return err
			}
			if err := json.Unmarshal([]byte(acct), &ri.accounts); err != nil {
				rows.Close()
				return fmt.Errorf("reservation %s accounts_json: %w", id, err)
			}
			reservations[id] = ri
			if openStates[ri.state] {
				for _, a := range ri.accounts {
					openHeld[a] += ri.reserve
				}
			}
		}
		rows.Close()
		rep.Reservations = len(reservations)

		knownAccounts := map[string]bool{}
		accounts, err := tx.QueryContext(ctx, `SELECT `+accountCols+` FROM budget_accounts ORDER BY id`)
		if err != nil {
			return err
		}
		for accounts.Next() {
			b, err := scanAccount(accounts)
			if err != nil {
				accounts.Close()
				return err
			}
			rep.Accounts++
			knownAccounts[b.ID] = true
			s := entrySums[b.ID]
			if b.HeldMicros != s.held || b.SettledMicros != s.settled || b.ExcessMicros != s.excess {
				drift("account %s balance (held %d, settled %d, excess %d) != entry sums (held %d, settled %d, excess %d)",
					b.ID, b.HeldMicros, b.SettledMicros, b.ExcessMicros, s.held, s.settled, s.excess)
			}
			if b.HeldMicros != openHeld[b.ID] {
				drift("account %s held %d != sum of open reservations %d", b.ID, b.HeldMicros, openHeld[b.ID])
			}
			if b.LimitMicros != nil && b.SettledMicros-b.ExcessMicros+b.HeldMicros > *b.LimitMicros {
				drift("account %s violates settled - excess + held <= limit", b.ID)
			}
		}
		accounts.Close()

		type resAcct struct{ res, acct string }
		heldNet := map[resAcct]int64{}
		settledNet := map[resAcct]int64{}
		chargedNet := map[resAcct]int64{}
		overrunNet := map[resAcct]int64{}
		entryAccounts := map[string]map[string]bool{}
		rows, err = tx.QueryContext(ctx, `SELECT reservation_id, account_id, sum(held_delta_micros),
			sum(CASE WHEN kind = 'settle' THEN settled_delta_micros ELSE 0 END),
			sum(CASE WHEN kind IN ('settle', 'provisional', 'adjust') THEN settled_delta_micros ELSE 0 END),
			sum(CASE WHEN kind = 'overrun' THEN excess_delta_micros ELSE 0 END)
			FROM ledger_entries WHERE reservation_id IS NOT NULL GROUP BY reservation_id, account_id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k resAcct
			var h, s, c, o int64
			if err := rows.Scan(&k.res, &k.acct, &h, &s, &c, &o); err != nil {
				rows.Close()
				return err
			}
			heldNet[k], settledNet[k], chargedNet[k], overrunNet[k] = h, s, c, o
			if entryAccounts[k.res] == nil {
				entryAccounts[k.res] = map[string]bool{}
			}
			entryAccounts[k.res][k.acct] = true
		}
		rows.Close()
		attemptCost := map[string]int64{}
		rows, err = tx.QueryContext(ctx, `SELECT reservation_id, coalesce(sum(cost_micros), 0) FROM attempts WHERE usage_state = 'reported' GROUP BY reservation_id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var c int64
			if err := rows.Scan(&id, &c); err != nil {
				rows.Close()
				return err
			}
			attemptCost[id] = c
		}
		rows.Close()
		ids := make([]string, 0, len(reservations))
		for id := range reservations {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			ri := reservations[id]
			listed := map[string]bool{}
			for _, a := range ri.accounts {
				listed[a] = true
				if !knownAccounts[a] {
					drift("reservation %s references unknown account %s", id, a)
				}
			}
			for a := range entryAccounts[id] {
				if !listed[a] {
					drift("reservation %s has entries on account %s outside its accounts_json", id, a)
				}
			}
			if ri.state == StateSettled && attemptCost[id] != ri.settled {
				drift("reservation %s reported attempt costs %d != settled_micros %d", id, attemptCost[id], ri.settled)
			}
			if ri.settled != 0 && unchargedStates[ri.state] {
				drift("reservation %s in state %s has settled_micros %d", id, ri.state, ri.settled)
			}
			for _, a := range ri.accounts {
				k := resAcct{id, a}
				want := int64(0)
				if openStates[ri.state] {
					want = ri.reserve
				}
				if heldNet[k] != want {
					drift("reservation %s (%s) net hold on %s = %d, want %d", id, ri.state, a, heldNet[k], want)
				}
				switch {
				case ri.state == StateSettled:
					if settledNet[k] != ri.settled {
						drift("reservation %s settle entries on %s = %d, want settled_micros %d", id, a, settledNet[k], ri.settled)
					}
					if want := max(0, ri.settled-ri.reserve); overrunNet[k] != want {
						drift("reservation %s overrun on %s = %d, want %d", id, a, overrunNet[k], want)
					}
					if chargedNet[k] != settledNet[k] {
						drift("reservation %s is settled but has provisional/adjust entries on %s", id, a)
					}
				case ri.state == StateProvisional || ri.state == StateReconciled:
					if chargedNet[k] != ri.settled {
						drift("reservation %s (%s) charge entries on %s = %d, want settled_micros %d", id, ri.state, a, chargedNet[k], ri.settled)
					}
				case unchargedStates[ri.state]:
					if chargedNet[k] != 0 || overrunNet[k] != 0 {
						drift("reservation %s in state %s has charge/overrun entries on %s", id, ri.state, a)
					}
				}
			}
		}
		return nil
	})
	return rep, err
}
