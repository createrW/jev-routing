package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"jevrouting/internal/pricing"
	"jevrouting/internal/store"
)

type grantRow struct {
	Kind         string
	Status       string
	ExpiresAt    int64
	DepartmentID string
	BudgetPolicy string
	PrincipalID  string
}

func loadGrant(ctx context.Context, tx *sql.Tx, grantID string) (grantRow, error) {
	var g grantRow
	err := tx.QueryRowContext(ctx, `SELECT kind, status, expires_at, coalesce(department_id, ''), budget_policy, principal_id FROM grants WHERE id = ?`, grantID).
		Scan(&g.Kind, &g.Status, &g.ExpiresAt, &g.DepartmentID, &g.BudgetPolicy, &g.PrincipalID)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrGrantNotFound
	}
	return g, err
}

// Admit 在一个 BEGIN IMMEDIATE 事务内完成准入（KTD5）：重查 grant 状态与过期（账本时钟），
// 按候选顺序选第一个放得下的，写入 reservation（含价格快照与部门快照）与 hold 分录。
// 没有候选放得下时整体回滚，不写任何行。
func (l *Ledger) Admit(ctx context.Context, req AdmitRequest) (*Admission, error) {
	if len(req.Candidates) == 0 {
		return nil, ErrNoCandidates
	}
	for i, c := range req.Candidates {
		if err := validateCandidate(c, req); err != nil {
			return nil, fmt.Errorf("%w: candidate %d (%s): %v", ErrInvalidRequest, i, c.Model, err)
		}
	}
	var adm *Admission
	err := l.st.WriteTx(ctx, func(tx *sql.Tx) error {
		now := l.now()
		g, err := loadGrant(ctx, tx, req.GrantID)
		if err != nil {
			return err
		}
		switch {
		case g.Status == "revoked":
			return ErrKeyRevoked
		case g.Status == "expired" || !now.Before(store.FromMillis(g.ExpiresAt)):
			return ErrKeyExpired
		case g.Status != "active":
			return ErrGrantNotActive
		}
		// 每日额度（KTD1）：授权所属人员当天的额度账户排在路径账户的最前面，放不下时优先报告它。
		// BYOK 内部绑定 grant（kind='byok'）使用用户自己的上游凭据，不扣减企业共享每日额度或部门预算，仅受自身账户与账本状态机约束。
		p, err := loadPrincipal(ctx, tx, g.PrincipalID)
		if err != nil {
			return err
		}
		switch {
		case !p.Active || p.Suspended:
			return ErrPrincipalInactive
		case g.Kind != "byok" && p.DepartmentID == "":
			return ErrNoDepartment
		}
		nowMs := store.Millis(now)
		day := l.QuotaDay(now)
		var accounts []AccountBalance
		if g.Kind == "byok" {
			accounts, err = loadPathAccounts(ctx, tx, req.GrantID, "")
			if err != nil {
				return err
			}
		} else {
			quota, err := l.ensureQuotaAccount(ctx, tx, g.PrincipalID, p, day, nowMs)
			if err != nil {
				return err
			}
			path, err := loadPathAccounts(ctx, tx, req.GrantID, g.DepartmentID)
			if err != nil {
				return err
			}
			accounts = append([]AccountBalance{quota}, path...)
		}

		chosen, considered := -1, 0
		var first *BudgetInsufficientError
		minW := int64(0)
		for i, c := range req.Candidates {
			if g.BudgetPolicy == PolicyReject && c.Tier != req.DesiredTier {
				continue
			}
			if considered == 0 || c.ReserveMicros < minW {
				minW = c.ReserveMicros
			}
			considered++
			if a := firstNotFitting(accounts, c.ReserveMicros); a != nil {
				if first == nil {
					first = &BudgetInsufficientError{AccountID: a.ID, Kind: AccountKind(a.ID), LimitMicros: *a.LimitMicros,
						SettledMicros: a.SettledMicros, HeldMicros: a.HeldMicros, RemainingMicros: a.Remaining()}
					if first.Kind == AccountQuota {
						first.QuotaDay = day
						first.ResetAt, _ = l.ResetAt(day)
					}
				}
				continue
			}
			chosen = i
			break
		}
		if chosen < 0 {
			if considered == 0 {
				return ErrNoCandidates
			}
			first.RequiredMicros = minW
			return first
		}

		c := req.Candidates[chosen]
		route, err := json.Marshal(c)
		if err != nil {
			return err
		}
		ids := make([]string, len(accounts))
		for i, a := range accounts {
			ids[i] = a.ID
		}
		acctJSON, _ := json.Marshal(ids)
		if _, err := tx.ExecContext(ctx, `INSERT INTO reservations
			(id, grant_id, department_id, accounts_json, state, reserve_micros, route_json, prompt_tokens_est, max_output_tokens, tail_allowance_tokens,
			 principal_id, team_id, quota_day, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'held', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			req.ReservationID, req.GrantID, g.DepartmentID, string(acctJSON), c.ReserveMicros, string(route),
			req.PromptTokensEst, req.MaxOutputTokens, req.TailAllowanceTokens, g.PrincipalID, nullStr(p.TeamID), day, nowMs, nowMs); err != nil {
			if store.IsUnique(err) {
				return ErrReservationExists
			}
			return err
		}
		for i := range accounts {
			a := &accounts[i]
			if err := applyEntry(ctx, tx, entry{
				IdemKey: "res:" + req.ReservationID + ":hold:" + a.ID, AccountID: a.ID, ReservationID: req.ReservationID, Kind: "hold",
				Amount: c.ReserveMicros, HeldDelta: c.ReserveMicros, ActorKind: store.ActorSystem, ActorID: ActorGateway,
				DepartmentID: g.DepartmentID, GrantID: req.GrantID, Model: c.Model,
			}, nowMs); err != nil {
				return err
			}
			a.HeldMicros += c.ReserveMicros
		}
		adm = &Admission{ReservationID: req.ReservationID, Chosen: c, ChosenIndex: chosen,
			Downgraded: c.Tier != req.DesiredTier, DepartmentID: g.DepartmentID, TeamID: p.TeamID, QuotaDay: day, Accounts: accounts}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return adm, nil
}

type reservationRow struct {
	ID            string
	GrantID       string
	DepartmentID  string
	Accounts      []string
	State         string
	ReserveMicros int64
	SettledMicros int64
	Route         Candidate
}

func loadReservation(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (reservationRow, error) {
	var r reservationRow
	var acct, route string
	err := q.QueryRowContext(ctx, `SELECT id, grant_id, department_id, accounts_json, state, reserve_micros, settled_micros, route_json
		FROM reservations WHERE id = ?`, id).Scan(&r.ID, &r.GrantID, &r.DepartmentID, &acct, &r.State, &r.ReserveMicros, &r.SettledMicros, &route)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrReservationNotFound
	}
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal([]byte(acct), &r.Accounts); err != nil {
		return r, fmt.Errorf("reservation %s accounts_json: %w", id, err)
	}
	if err := json.Unmarshal([]byte(route), &r.Route); err != nil {
		return r, fmt.Errorf("reservation %s route_json: %w", id, err)
	}
	return r, nil
}

func (r reservationRow) price(model string) (pricing.Price, bool) {
	for _, a := range r.Route.Chain {
		if a.Model == model {
			return a.Price, true
		}
	}
	return pricing.Price{}, false
}

type attemptRow struct {
	No    int
	Model string
	State string
}

func loadAttempts(ctx context.Context, tx *sql.Tx, resID string) ([]attemptRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT attempt_no, model, usage_state FROM attempts WHERE reservation_id = ? ORDER BY attempt_no`, resID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []attemptRow
	for rows.Next() {
		var a attemptRow
		if err := rows.Scan(&a.No, &a.Model, &a.State); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Finalize 是唯一的结算决策点（KTD6），幂等：reservation 不在 held 时直接返回现状且没有副作用。
// 判定依据是 attempt 级终态矩阵：存在 ambiguous → usage_unknown（整个预留保持冻结、打开对账项，
// reported 的费用只记在 attempt 行上）；否则存在 reported → settled（按价格快照计费，超出预留记 overrun）；
// 否则（全部 none_definitive 或从未发出）→ released。
//
// 调用方必须传入与客户端请求解耦的 context（客户端断开不应让结算回滚）；提交前后被取消时重试是安全的。
func (l *Ledger) Finalize(ctx context.Context, req FinalizeRequest) (*FinalizeResult, error) {
	var res *FinalizeResult
	err := l.st.WriteTx(ctx, func(tx *sql.Tx) error {
		nowMs := store.Millis(l.now())
		r, err := loadReservation(ctx, tx, req.ReservationID)
		if err != nil {
			return err
		}
		if r.State != StateHeld {
			res = &FinalizeResult{State: r.State, SettledMicros: r.SettledMicros, AlreadyFinal: true}
			return nil
		}
		registered, err := loadAttempts(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		known := map[int]attemptRow{}
		for _, a := range registered {
			known[a.No] = a
		}
		evidence := map[int]AttemptEvidence{}
		for _, e := range req.Attempts {
			if _, ok := known[e.AttemptNo]; !ok {
				return fmt.Errorf("%w: reservation %s attempt %d", ErrAttemptNotRegistered, r.ID, e.AttemptNo)
			}
			if _, dup := evidence[e.AttemptNo]; dup {
				return fmt.Errorf("%w: duplicate evidence for attempt %d", ErrInvalidEvidence, e.AttemptNo)
			}
			if err := validateEvidence(e); err != nil {
				return fmt.Errorf("%w: attempt %d: %v", ErrInvalidEvidence, e.AttemptNo, err)
			}
			evidence[e.AttemptNo] = e
		}
		defaultReason := req.DefaultAmbiguousReason
		if defaultReason == "" {
			defaultReason = "missing_evidence"
		}
		// 先算出全部已定价 reported attempt 的精确成本，请求合计只取整一次再分摊（避免伪造 overrun 或漏记小额费用）。
		// 未定价（Unpriced=true）的 attempt 保持 cost_micros=NULL 且 pricing_known=0，不填 0 假装免费。
		var picos []pricing.Pico
		var picoAttempts []int
		unpricedReported := map[int]bool{}
		for _, a := range registered {
			if e, ok := evidence[a.No]; ok && e.UsageState == UsageReported {
				price, ok := r.price(a.Model)
				if !ok {
					return fmt.Errorf("ledger: no price snapshot for %s in reservation %s", a.Model, r.ID)
				}
				if price.Unpriced {
					unpricedReported[a.No] = true
					continue
				}
				picos = append(picos, price.Cost(e.PromptTokens, e.CompletionTokens))
				picoAttempts = append(picoAttempts, a.No)
			}
		}
		total, alloc := pricing.AllocateRounded(picos)
		allocated := map[int]int64{}
		for i, no := range picoAttempts {
			allocated[no] = alloc[i]
		}

		type settled struct {
			no    int
			model string
			cost  int64
		}
		var reportedAttempts []settled
		var ambiguous []AttemptEvidence
		for _, a := range registered {
			e, ok := evidence[a.No]
			if !ok {
				// 已登记（已发出）却没有终态证据：按未知处理，宁可冻结也不漏记。
				e = AttemptEvidence{AttemptNo: a.No, UsageState: UsageAmbiguous, Outcome: defaultReason}
			}
			var cost sql.NullInt64
			var prompt, completion sql.NullInt64
			pricingKnown := 1
			switch e.UsageState {
			case UsageReported:
				prompt = sql.NullInt64{Int64: e.PromptTokens, Valid: true}
				completion = sql.NullInt64{Int64: e.CompletionTokens, Valid: true}
				if unpricedReported[a.No] {
					pricingKnown = 0
					reportedAttempts = append(reportedAttempts, settled{no: a.No, model: a.Model, cost: 0})
				} else {
					c := allocated[a.No]
					cost = sql.NullInt64{Int64: c, Valid: true}
					reportedAttempts = append(reportedAttempts, settled{no: a.No, model: a.Model, cost: c})
				}
			case UsageAmbiguous:
				ambiguous = append(ambiguous, e)
			case UsageNoneDefinitive:
			}
			if _, err := tx.ExecContext(ctx, `UPDATE attempts SET usage_state = ?, outcome = ?, status_code = ?, error_code = ?,
				prompt_tokens = ?, completion_tokens = ?, cost_micros = ?, pricing_known = ?, usage_estimated = ?, delivered_output_tokens_est = ?,
				first_content_at = ?, completed_at = ?, bifrost_log_id = ? WHERE reservation_id = ? AND attempt_no = ? AND usage_state = 'pending'`,
				e.UsageState, nullStr(e.Outcome), nullInt(e.StatusCode), nullStr(e.ErrorCode), prompt, completion, cost, pricingKnown,
				boolInt(e.UsageEstimated), nullPtr(e.DeliveredOutputTokensEst), nullTime(e.FirstContentAt), nullTimeOr(e.CompletedAt, nowMs),
				nullStr(e.BifrostLogID), r.ID, a.No); err != nil {
				return err
			}
		}

		switch {
		case len(ambiguous) > 0:
			if err := transition(ctx, tx, r.ID, StateUsageUnknown, 0, nowMs, false); err != nil {
				return err
			}
			res = &FinalizeResult{State: StateUsageUnknown}
			for _, e := range ambiguous {
				id := store.NewID()
				details, _ := json.Marshal(map[string]any{"outcome": e.Outcome, "status_code": e.StatusCode,
					"delivered_output_tokens_est": e.DeliveredOutputTokensEst, "usage_estimated": e.UsageEstimated})
				if _, err := tx.ExecContext(ctx, `INSERT INTO reconciliation_items
					(id, reservation_id, attempt_no, kind, reason, status, details_json, created_at, updated_at)
					VALUES (?, ?, ?, 'usage_unknown', ?, 'open', ?, ?, ?)`,
					id, r.ID, e.AttemptNo, reasonOf(e), string(details), nowMs, nowMs); err != nil {
					return err
				}
				res.ReconciliationItems = append(res.ReconciliationItems, id)
			}
			return nil

		case len(reportedAttempts) > 0:
			overrun := max(0, total-r.ReserveMicros)
			for _, acct := range r.Accounts {
				if err := l.release(ctx, tx, r, acct, nowMs); err != nil {
					return err
				}
				if overrun > 0 {
					if err := applyEntry(ctx, tx, entry{IdemKey: "res:" + r.ID + ":overrun:" + acct, AccountID: acct, ReservationID: r.ID,
						Kind: "overrun", Amount: overrun, ExcessDelta: overrun, ActorKind: store.ActorSystem, ActorID: ActorGateway,
						DepartmentID: r.DepartmentID, GrantID: r.GrantID, Model: r.Route.Model}, nowMs); err != nil {
						return err
					}
				}
				sort.Slice(reportedAttempts, func(i, j int) bool { return reportedAttempts[i].no < reportedAttempts[j].no })
				for _, s := range reportedAttempts {
					if s.cost == 0 {
						continue
					}
					no := s.no
					if err := applyEntry(ctx, tx, entry{IdemKey: "res:" + r.ID + ":a" + strconv.Itoa(s.no) + ":settle:" + acct, AccountID: acct,
						ReservationID: r.ID, AttemptNo: &no, Kind: "settle", Amount: s.cost, SettledDelta: s.cost,
						ActorKind: store.ActorSystem, ActorID: ActorGateway, DepartmentID: r.DepartmentID, GrantID: r.GrantID, Model: s.model}, nowMs); err != nil {
						return err
					}
				}
			}
			if err := transition(ctx, tx, r.ID, StateSettled, total, nowMs, true); err != nil {
				return err
			}
			res = &FinalizeResult{State: StateSettled, SettledMicros: total, OverrunMicros: overrun}
			return nil

		default:
			for _, acct := range r.Accounts {
				if err := l.release(ctx, tx, r, acct, nowMs); err != nil {
					return err
				}
			}
			if err := transition(ctx, tx, r.ID, StateReleased, 0, nowMs, true); err != nil {
				return err
			}
			res = &FinalizeResult{State: StateReleased}
			if req.SweepReason != "" && len(registered) == 0 {
				id := store.NewID()
				if _, err := tx.ExecContext(ctx, `INSERT INTO reconciliation_items
					(id, reservation_id, kind, reason, status, details_json, created_at, updated_at)
					VALUES (?, ?, 'usage_unknown', ?, 'open', '{"recheck":true}', ?, ?)`, id, r.ID, req.SweepReason, nowMs, nowMs); err != nil {
					return err
				}
				res.ReconciliationItems = append(res.ReconciliationItems, id)
			}
			return nil
		}
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// release 释放 reservation 在某个账户上的全部 hold。
func (l *Ledger) release(ctx context.Context, tx *sql.Tx, r reservationRow, acct string, nowMs int64) error {
	return applyEntry(ctx, tx, entry{IdemKey: "res:" + r.ID + ":release:" + acct, AccountID: acct, ReservationID: r.ID, Kind: "release",
		Amount: -r.ReserveMicros, HeldDelta: -r.ReserveMicros, ActorKind: store.ActorSystem, ActorID: ActorGateway,
		DepartmentID: r.DepartmentID, GrantID: r.GrantID, Model: r.Route.Model}, nowMs)
}

// transition 以条件 UPDATE 把 reservation 从 held 迁移到新状态。
func transition(ctx context.Context, tx *sql.Tx, id, state string, settled int64, nowMs int64, final bool) error {
	var finalizedAt any
	if final {
		finalizedAt = nowMs
	}
	res, err := tx.ExecContext(ctx, `UPDATE reservations SET state = ?, settled_micros = ?, finalized_at = ?, updated_at = ?
		WHERE id = ? AND state = 'held'`, state, settled, finalizedAt, nowMs, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("%w: %s", ErrReservationFinal, id)
	}
	return nil
}

func reasonOf(e AttemptEvidence) string {
	if e.Outcome != "" {
		return e.Outcome
	}
	return "unknown_usage"
}

func nullInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullPtr(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// maxReserveMicros 是单个预留额的上限（$10M），防止整数溢出与明显错误的输入。
const maxReserveMicros = 10_000_000_000_000

// validateCandidate 用链上的价格快照重算最小预留额并交叉校验调用方给出的 W（KTD5）：
// W 低于链的最坏成本意味着预算准入会被低估。
func validateCandidate(c Candidate, req AdmitRequest) error {
	if len(c.Chain) == 0 {
		return fmt.Errorf("empty chain")
	}
	if c.Chain[0].Model != c.Model {
		return fmt.Errorf("chain head %s differs from candidate model", c.Chain[0].Model)
	}
	if req.PromptTokensEst < 0 || req.TailAllowanceTokens < 0 {
		return fmt.Errorf("negative token estimate")
	}
	bounds := make([]pricing.AttemptBound, len(c.Chain))
	allUnpriced := true
	for i, a := range c.Chain {
		if a.MaxOutputTokens <= 0 {
			return fmt.Errorf("chain attempt %d (%s) has no output bound", i, a.Model)
		}
		if !a.Price.Unpriced {
			allUnpriced = false
			if a.Price.InputMicroUSDPerMTok <= 0 || a.Price.OutputMicroUSDPerMTok <= 0 {
				return fmt.Errorf("chain attempt %d (%s) has no price", i, a.Model)
			}
		}
		bounds[i] = pricing.AttemptBound{Price: a.Price, MaxOutputTokens: a.MaxOutputTokens}
	}
	minW := pricing.ReserveMicros(req.PromptTokensEst, bounds, req.TailAllowanceTokens)
	minAllowed := max(minW, 1)
	if allUnpriced {
		minAllowed = 0
	}
	if c.ReserveMicros < minAllowed || c.ReserveMicros < 0 || c.ReserveMicros > maxReserveMicros {
		return fmt.Errorf("reserve %d outside [%d, %d]", c.ReserveMicros, minAllowed, int64(maxReserveMicros))
	}
	return nil
}

// validateEvidence 在任何写入之前校验单个 attempt 的证据。
func validateEvidence(e AttemptEvidence) error {
	switch e.UsageState {
	case UsageReported, UsageNoneDefinitive, UsageAmbiguous:
	default:
		return fmt.Errorf("unknown usage_state %q", e.UsageState)
	}
	if e.PromptTokens < 0 || e.CompletionTokens < 0 || e.PromptTokens > MaxTokensPerAttempt || e.CompletionTokens > MaxTokensPerAttempt {
		return fmt.Errorf("token counts out of range (%d, %d)", e.PromptTokens, e.CompletionTokens)
	}
	if d := e.DeliveredOutputTokensEst; d != nil && (*d < 0 || *d > MaxTokensPerAttempt) {
		return fmt.Errorf("delivered output estimate out of range (%d)", *d)
	}
	return nil
}
