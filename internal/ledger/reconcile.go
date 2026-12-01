package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	"jevrouting/internal/pricing"
	"jevrouting/internal/store"
)

// 对账相关的类型化错误。
var (
	ErrNotReconcilable   = errors.New("ledger: reservation is not in a reconcilable state")
	ErrItemNotOpen       = errors.New("ledger: reconciliation item is not open")
	ErrItemNotFound      = errors.New("ledger: reconciliation item not found")
	ErrSelfAdjustment    = errors.New("ledger: the grant's applicant cannot adjust their own charges")
	ErrAdjustmentInvalid = errors.New("ledger: invalid adjustment")
)

// Resolution 是对账项的处理结果。
const (
	ResolutionAccepted  = "accepted"
	ResolutionAdjusted  = "adjusted"
	ResolutionLateUsage = "late_usage"
	ResolutionSettled   = "settled"
)

// SweepReasonNoAttempts 是清扫器释放没有任何 attempt 的预留时打开的复核项原因（宽限期后查 Bifrost 日志复核）。
const SweepReasonNoAttempts = "swept_no_attempts"

type reconAttempt struct {
	No               int
	Model            string
	State            string
	Cost             sql.NullInt64
	Delivered        sql.NullInt64
	PromptTokens     sql.NullInt64
	CompletionTokens sql.NullInt64
	PricingKnown     int
}

type reconReservation struct {
	reservationRow
	PromptTokensEst int64
	MaxOutputTokens int64
	TailAllowance   int64
	PrincipalID     string
}

func loadReconReservation(ctx context.Context, tx *sql.Tx, id string) (reconReservation, error) {
	var r reconReservation
	base, err := loadReservation(ctx, tx, id)
	if err != nil {
		return r, err
	}
	r.reservationRow = base
	err = tx.QueryRowContext(ctx, `SELECT r.prompt_tokens_est, r.max_output_tokens, r.tail_allowance_tokens, g.principal_id
		FROM reservations r JOIN grants g ON g.id = r.grant_id WHERE r.id = ?`, id).
		Scan(&r.PromptTokensEst, &r.MaxOutputTokens, &r.TailAllowance, &r.PrincipalID)
	return r, err
}

func loadReconAttempts(ctx context.Context, tx *sql.Tx, id string) ([]reconAttempt, error) {
	rows, err := tx.QueryContext(ctx, `SELECT attempt_no, model, usage_state, cost_micros, delivered_output_tokens_est, prompt_tokens, completion_tokens, pricing_known
		FROM attempts WHERE reservation_id = ? ORDER BY attempt_no`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []reconAttempt
	for rows.Next() {
		var a reconAttempt
		if err := rows.Scan(&a.No, &a.Model, &a.State, &a.Cost, &a.Delivered, &a.PromptTokens, &a.CompletionTokens, &a.PricingKnown); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// transitionFrom 以条件 UPDATE 迁移 reservation 状态。
func transitionFrom(ctx context.Context, tx *sql.Tx, id, from, to string, settled, nowMs int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE reservations SET state = ?, settled_micros = ?, finalized_at = coalesce(finalized_at, ?), updated_at = ?
		WHERE id = ? AND state = ?`, to, settled, nowMs, nowMs, id, from)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("%w: %s is not %s", ErrNotReconcilable, id, from)
	}
	return nil
}

func resolveItems(ctx context.Context, tx *sql.Tx, resID string, attemptNo *int, resolution, actorKind, actorID string, nowMs int64) error {
	q := `UPDATE reconciliation_items SET status = 'resolved', resolution = ?, resolved_at = ?, resolved_by_kind = ?, resolved_by_id = ?, updated_at = ?
		WHERE reservation_id = ? AND kind = 'usage_unknown' AND status = 'open'`
	args := []any{resolution, nowMs, actorKind, actorID, nowMs, resID}
	if attemptNo != nil {
		q += ` AND attempt_no = ?`
		args = append(args, *attemptNo)
	}
	_, err := tx.ExecContext(ctx, q, args...)
	return err
}

// ProvisionalSettle 对宽限期后仍无法确认 usage 的请求做临时结算（KTD6）：usage_unknown → provisional。
// reported attempt 按实际计费；每个 ambiguous attempt 临时计费 min(剩余预留, 输入 + 输出(已交付估算 + tail))，
// tail = min(有效输出上限 − 已交付估算, tail_allowance)；缺少已交付估算（崩溃且无证据）时取整个剩余预留。
// 剩余预留释放；对账项保持 open，等待迟到 usage 或运维处理。幂等：不在 usage_unknown 时返回现状。
func (l *Ledger) ProvisionalSettle(ctx context.Context, reservationID string) (*FinalizeResult, error) {
	var res *FinalizeResult
	err := l.st.WriteTx(ctx, func(tx *sql.Tx) error {
		nowMs := store.Millis(l.now())
		r, err := loadReconReservation(ctx, tx, reservationID)
		if err != nil {
			return err
		}
		if r.State != StateUsageUnknown {
			res = &FinalizeResult{State: r.State, SettledMicros: r.SettledMicros, AlreadyFinal: true}
			return nil
		}
		attempts, err := loadReconAttempts(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		var reported int64
		for _, a := range attempts {
			if a.State == UsageReported {
				reported += a.Cost.Int64
			}
		}
		remaining := max(r.ReserveMicros-reported, 0)
		amounts := map[int]int64{}
		var unbounded []int
		for _, a := range attempts {
			if a.State != UsageAmbiguous {
				continue
			}
			price, ok := r.price(a.Model)
			if !ok {
				return fmt.Errorf("ledger: no price snapshot for %s in reservation %s", a.Model, r.ID)
			}
			if price.Unpriced {
				amounts[a.No] = 0
				continue
			}
			if !a.Delivered.Valid {
				unbounded = append(unbounded, a.No)
				continue
			}
			d := a.Delivered.Int64
			tail := min(max(r.MaxOutputTokens-d, 0), r.TailAllowance)
			est := (price.Input(r.PromptTokensEst) + price.Output(d+tail)).CeilMicros()
			amt := min(est, remaining)
			amounts[a.No] = amt
			remaining -= amt
		}
		if len(unbounded) > 0 {
			amounts[unbounded[0]] += remaining
			remaining = 0
		}
		var provisional int64
		for _, v := range amounts {
			provisional += v
		}
		overrun := max(0, reported-r.ReserveMicros)
		for _, acct := range r.Accounts {
			if err := l.release(ctx, tx, r.reservationRow, acct, nowMs); err != nil {
				return err
			}
			if overrun > 0 {
				if err := applyEntry(ctx, tx, entry{IdemKey: "res:" + r.ID + ":overrun:" + acct, AccountID: acct, ReservationID: r.ID,
					Kind: "overrun", Amount: overrun, ExcessDelta: overrun, ActorKind: store.ActorSystem, ActorID: ActorReconciler,
					DepartmentID: r.DepartmentID, GrantID: r.GrantID, Model: r.Route.Model}, nowMs); err != nil {
					return err
				}
			}
			for _, a := range attempts {
				no := a.No
				switch {
				case a.State == UsageReported && a.Cost.Int64 > 0:
					if err := applyEntry(ctx, tx, entry{IdemKey: "res:" + r.ID + ":a" + strconv.Itoa(no) + ":settle:" + acct, AccountID: acct,
						ReservationID: r.ID, AttemptNo: &no, Kind: "settle", Amount: a.Cost.Int64, SettledDelta: a.Cost.Int64,
						ActorKind: store.ActorSystem, ActorID: ActorReconciler, DepartmentID: r.DepartmentID, GrantID: r.GrantID, Model: a.Model}, nowMs); err != nil {
						return err
					}
				case a.State == UsageAmbiguous && amounts[no] > 0:
					if err := applyEntry(ctx, tx, entry{IdemKey: "res:" + r.ID + ":a" + strconv.Itoa(no) + ":provisional:" + acct, AccountID: acct,
						ReservationID: r.ID, AttemptNo: &no, Kind: "provisional", Amount: amounts[no], SettledDelta: amounts[no],
						ActorKind: store.ActorSystem, ActorID: ActorReconciler, Reason: "provisional", DepartmentID: r.DepartmentID,
						GrantID: r.GrantID, Model: a.Model}, nowMs); err != nil {
						return err
					}
				}
			}
		}
		for no, amt := range amounts {
			if _, err := tx.ExecContext(ctx, `UPDATE reconciliation_items SET details_json = json_set(coalesce(details_json, '{}'), '$.provisional_micros', ?),
				updated_at = ? WHERE reservation_id = ? AND attempt_no = ? AND kind = 'usage_unknown' AND status = 'open'`, amt, nowMs, r.ID, no); err != nil {
				return err
			}
		}
		total := reported + provisional
		if err := transitionFrom(ctx, tx, r.ID, StateUsageUnknown, StateProvisional, total, nowMs); err != nil {
			return err
		}
		res = &FinalizeResult{State: StateProvisional, SettledMicros: total, OverrunMicros: overrun}
		return nil
	})
	return res, err
}

// ResolveRequest 是对一个 attempt 的确定 usage（来自 Bifrost 成功日志行或迟到的实时证据）。
type ResolveRequest struct {
	ReservationID    string
	AttemptNo        int
	Model            string // 只在 attempt 行不存在（清扫释放后复核）时用于登记
	PromptTokens     int64
	CompletionTokens int64
	BifrostLogID     string
}

// ResolveAttempt 用确定的 usage 解决一个 attempt（KTD6）：
//   - usage_unknown：attempt 改为 reported；没有其他 ambiguous attempt 时按实际结算（→ settled）；
//   - provisional：写一条带符号的 adjust（late_usage，金额 = 实际 − 临时）；没有其他 ambiguous attempt 时 → reconciled；
//   - released 且该 attempt 从未登记（清扫释放后复核发现调用证据）：登记为 reported 并以 adjust 计费（→ reconciled）。
//
// 先到的估算绝不吞掉后到的事实；超出预算上限的部分记为 excess。已经 reported 的 attempt 重复解决时没有副作用。
func (l *Ledger) ResolveAttempt(ctx context.Context, req ResolveRequest) (*FinalizeResult, error) {
	if req.PromptTokens < 0 || req.CompletionTokens < 0 || req.PromptTokens > MaxTokensPerAttempt || req.CompletionTokens > MaxTokensPerAttempt {
		return nil, fmt.Errorf("%w: token counts out of range", ErrInvalidEvidence)
	}
	var res *FinalizeResult
	err := l.st.WriteTx(ctx, func(tx *sql.Tx) error {
		nowMs := store.Millis(l.now())
		r, err := loadReconReservation(ctx, tx, req.ReservationID)
		if err != nil {
			return err
		}
		attempts, err := loadReconAttempts(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		var target *reconAttempt
		for i := range attempts {
			if attempts[i].No == req.AttemptNo {
				target = &attempts[i]
			}
		}
		if target != nil && target.State == UsageReported {
			res = &FinalizeResult{State: r.State, SettledMicros: r.SettledMicros, AlreadyFinal: true}
			return nil
		}
		switch {
		case r.State == StateReleased && target == nil:
			if req.AttemptNo < 0 || req.AttemptNo >= len(r.Route.Chain) || r.Route.Chain[req.AttemptNo].Model != req.Model {
				return fmt.Errorf("%w: attempt %d model %q is not in the approved chain", ErrModelNotApproved, req.AttemptNo, req.Model)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO attempts (reservation_id, attempt_no, model, dispatched_at, usage_state, outcome)
				VALUES (?, ?, ?, ?, 'ambiguous', 'swept_then_found')`, r.ID, req.AttemptNo, req.Model, nowMs); err != nil {
				return err
			}
			attempts = append(attempts, reconAttempt{No: req.AttemptNo, Model: req.Model, State: UsageAmbiguous})
			target = &attempts[len(attempts)-1]
		case target == nil || target.State != UsageAmbiguous:
			return fmt.Errorf("%w: attempt %d of %s is not ambiguous", ErrNotReconcilable, req.AttemptNo, r.ID)
		case r.State != StateUsageUnknown && r.State != StateProvisional:
			return fmt.Errorf("%w: %s is %s", ErrNotReconcilable, r.ID, r.State)
		}
		price, ok := r.price(target.Model)
		if !ok {
			return fmt.Errorf("ledger: no price snapshot for %s in reservation %s", target.Model, r.ID)
		}
		// 对所有已定价且 reported（含本次 target）的 attempt 统一执行整单一次 AllocateRounded，避免逐个取整产生 ±1 micro-USD 偏差或伪造 overrun。
		var picos []pricing.Pico
		var picoNos []int
		var oldReportedTotal int64
		for _, a := range attempts {
			if a.No == target.No {
				if !price.Unpriced {
					picos = append(picos, price.Cost(req.PromptTokens, req.CompletionTokens))
					picoNos = append(picoNos, a.No)
				}
				continue
			}
			if a.State == UsageReported {
				if a.Cost.Valid {
					oldReportedTotal += a.Cost.Int64
				}
				ap, hasPrice := r.price(a.Model)
				if hasPrice && !ap.Unpriced {
					picos = append(picos, ap.Cost(a.PromptTokens.Int64, a.CompletionTokens.Int64))
					picoNos = append(picoNos, a.No)
				}
			}
		}
		newReportedTotal, alloc := pricing.AllocateRounded(picos)
		allocated := map[int]int64{}
		for i, ano := range picoNos {
			allocated[ano] = alloc[i]
		}
		var targetCost sql.NullInt64
		pricingKnown := 1
		if price.Unpriced {
			pricingKnown = 0
		} else {
			targetCost = sql.NullInt64{Int64: allocated[target.No], Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET usage_state = 'reported', prompt_tokens = ?, completion_tokens = ?, cost_micros = ?,
			pricing_known = ?, usage_estimated = 0, bifrost_log_id = coalesce(?, bifrost_log_id), completed_at = coalesce(completed_at, ?)
			WHERE reservation_id = ? AND attempt_no = ? AND usage_state = 'ambiguous'`,
			req.PromptTokens, req.CompletionTokens, targetCost, pricingKnown, nullStr(req.BifrostLogID), nowMs, r.ID, target.No); err != nil {
			return err
		}
		target.State, target.Cost, target.PricingKnown = UsageReported, targetCost, pricingKnown
		target.PromptTokens = sql.NullInt64{Int64: req.PromptTokens, Valid: true}
		target.CompletionTokens = sql.NullInt64{Int64: req.CompletionTokens, Valid: true}
		for i := range attempts {
			if attempts[i].No == target.No {
				continue
			}
			if attempts[i].State == UsageReported {
				if c, ok := allocated[attempts[i].No]; ok && (!attempts[i].Cost.Valid || attempts[i].Cost.Int64 != c) {
					if _, err := tx.ExecContext(ctx, `UPDATE attempts SET cost_micros = ? WHERE reservation_id = ? AND attempt_no = ?`, c, r.ID, attempts[i].No); err != nil {
						return err
					}
					attempts[i].Cost = sql.NullInt64{Int64: c, Valid: true}
				}
			}
		}
		stillAmbiguous := false
		for _, a := range attempts {
			if a.State == UsageAmbiguous {
				stillAmbiguous = true
			}
		}
		no := target.No
		switch r.State {
		case StateUsageUnknown:
			if err := resolveItems(ctx, tx, r.ID, &no, ResolutionSettled, store.ActorSystem, ActorReconciler, nowMs); err != nil {
				return err
			}
			if stillAmbiguous {
				res = &FinalizeResult{State: StateUsageUnknown}
				return nil
			}
			total := newReportedTotal
			overrun := max(0, total-r.ReserveMicros)
			for _, acct := range r.Accounts {
				if err := l.release(ctx, tx, r.reservationRow, acct, nowMs); err != nil {
					return err
				}
				if overrun > 0 {
					if err := applyEntry(ctx, tx, entry{IdemKey: "res:" + r.ID + ":overrun:" + acct, AccountID: acct, ReservationID: r.ID,
						Kind: "overrun", Amount: overrun, ExcessDelta: overrun, ActorKind: store.ActorSystem, ActorID: ActorReconciler,
						DepartmentID: r.DepartmentID, GrantID: r.GrantID, Model: r.Route.Model}, nowMs); err != nil {
						return err
					}
				}
				for _, a := range attempts {
					if a.State != UsageReported || !a.Cost.Valid || a.Cost.Int64 == 0 {
						continue
					}
					ano := a.No
					if err := applyEntry(ctx, tx, entry{IdemKey: "res:" + r.ID + ":a" + strconv.Itoa(ano) + ":settle:" + acct, AccountID: acct,
						ReservationID: r.ID, AttemptNo: &ano, Kind: "settle", Amount: a.Cost.Int64, SettledDelta: a.Cost.Int64,
						ActorKind: store.ActorSystem, ActorID: ActorReconciler, DepartmentID: r.DepartmentID, GrantID: r.GrantID, Model: a.Model}, nowMs); err != nil {
						return err
					}
				}
			}
			if err := transitionFrom(ctx, tx, r.ID, StateUsageUnknown, StateSettled, total, nowMs); err != nil {
				return err
			}
			res = &FinalizeResult{State: StateSettled, SettledMicros: total, OverrunMicros: overrun}
			return nil

		default: // provisional，或 released 后复核发现的调用
			itemID, err := openItemFor(ctx, tx, r.ID, no)
			if err != nil {
				return err
			}
			var charged int64
			acct0 := r.Accounts[0]
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(settled_delta_micros), 0) FROM ledger_entries
				WHERE reservation_id = ? AND attempt_no = ? AND account_id = ? AND kind IN ('provisional', 'adjust')`, r.ID, no, acct0).Scan(&charged); err != nil {
				return err
			}
			// 净差额按整单一次取整的新合计与原已记 reported 合计之差计算，减去本 attempt 之前临时计费额。
			delta := (newReportedTotal - oldReportedTotal) - charged
			if delta != 0 {
				for _, acct := range r.Accounts {
					if err := l.adjust(ctx, tx, r, acct, &no, delta, "res:"+r.ID+":a"+strconv.Itoa(no)+":adjust:late_usage:"+acct,
						store.ActorSystem, ActorReconciler, ResolutionLateUsage, itemID, target.Model, nowMs); err != nil {
						return err
					}
				}
			}
			if err := resolveItems(ctx, tx, r.ID, &no, ResolutionLateUsage, store.ActorSystem, ActorReconciler, nowMs); err != nil {
				return err
			}
			if r.State == StateReleased {
				// 清扫释放时打开的复核项没有 attempt 号，一并解决。
				if err := resolveItems(ctx, tx, r.ID, nil, ResolutionLateUsage, store.ActorSystem, ActorReconciler, nowMs); err != nil {
					return err
				}
			}
			settled := r.SettledMicros + delta
			next := r.State
			if !stillAmbiguous {
				next = StateReconciled
			}
			if _, err := tx.ExecContext(ctx, `UPDATE reservations SET state = ?, settled_micros = ?, finalized_at = coalesce(finalized_at, ?), updated_at = ?
				WHERE id = ? AND state = ?`, next, settled, nowMs, nowMs, r.ID, r.State); err != nil {
				return err
			}
			res = &FinalizeResult{State: next, SettledMicros: settled}
			return nil
		}
	})
	return res, err
}

// openItemFor 返回 attempt 的 open usage_unknown 对账项；清扫释放的复核项没有 attempt 号，按 reservation 取。
func openItemFor(ctx context.Context, tx *sql.Tx, resID string, attemptNo int) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM reconciliation_items WHERE reservation_id = ? AND kind = 'usage_unknown' AND status = 'open'
		AND (attempt_no = ? OR attempt_no IS NULL) ORDER BY attempt_no IS NULL, created_at LIMIT 1`, resID, attemptNo).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: no open item for %s attempt %d", ErrItemNotOpen, resID, attemptNo)
	}
	return id, err
}

// adjust 写一条带符号的 adjust 分录；正向调整超出预算上限的部分同时记为 excess，保持账户不变量。
func (l *Ledger) adjust(ctx context.Context, tx *sql.Tx, r reconReservation, acct string, attemptNo *int, delta int64, idem,
	actorKind, actorID, reason, itemID, model string, nowMs int64) error {
	var excess int64
	if delta > 0 {
		var limit sql.NullInt64
		var held, settled, ex int64
		if err := tx.QueryRowContext(ctx, `SELECT limit_micros, held_micros, settled_micros, excess_micros FROM budget_accounts WHERE id = ?`, acct).
			Scan(&limit, &held, &settled, &ex); err != nil {
			return err
		}
		if limit.Valid {
			excess = max(0, settled+delta-ex+held-limit.Int64)
		}
	}
	return applyEntry(ctx, tx, entry{IdemKey: idem, AccountID: acct, ReservationID: r.ID, AttemptNo: attemptNo, Kind: "adjust",
		Amount: delta, SettledDelta: delta, ExcessDelta: excess, ActorKind: actorKind, ActorID: actorID, Reason: reason,
		ReconciliationItemID: itemID, DepartmentID: r.DepartmentID, GrantID: r.GrantID, Model: model}, nowMs)
}

// MaxAdjustMicros 是单次人工调整金额的绝对值上限（$10,000）：防止误输入与金额运算溢出（KTD15）。
const MaxAdjustMicros int64 = 10_000_000_000

// ItemAction 是运维对一个对账项的处理。
type ItemAction struct {
	ItemID    string
	ActorKind string
	ActorID   string
	Reason    string
	// AdjustMicros 非零时写一条人工 adjust（带符号）；为零表示接受当前结果。
	AdjustMicros int64
	// Audit 非空时在同一事务内调用，使审计行与账本调整一起提交或一起回滚（KTD22）；state 为处理后的 reservation 状态。
	Audit func(ctx context.Context, tx *sql.Tx, state string) error
}

// ResolveItem 由运维接受或调整一个对账项（KTD22：调整必须带 actor、reason 与对账项 id，且调整者不能是申请人）。
// 当 reservation 不再有 open 的 usage_unknown 项时，provisional 转为 reconciled。
func (l *Ledger) ResolveItem(ctx context.Context, a ItemAction) (string, error) {
	if a.Reason == "" || a.ActorID == "" {
		return "", fmt.Errorf("%w: actor and reason are required", ErrAdjustmentInvalid)
	}
	if a.AdjustMicros > MaxAdjustMicros || a.AdjustMicros < -MaxAdjustMicros {
		return "", fmt.Errorf("%w: the adjustment must be within ±%d micro-USD", ErrAdjustmentInvalid, MaxAdjustMicros)
	}
	var state string
	err := l.st.WriteTx(ctx, func(tx *sql.Tx) error {
		nowMs := store.Millis(l.now())
		var resID sql.NullString
		var status string
		var attemptNo sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT reservation_id, status, attempt_no FROM reconciliation_items WHERE id = ?`, a.ItemID).
			Scan(&resID, &status, &attemptNo)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrItemNotFound
		}
		if err != nil {
			return err
		}
		if status != "open" {
			return ErrItemNotOpen
		}
		resolution := ResolutionAccepted
		var r reconReservation
		if resID.Valid {
			if r, err = loadReconReservation(ctx, tx, resID.String); err != nil {
				return err
			}
			state = r.State
		}
		// 预留仍冻结 W 时接受对账项会使其不再被对账器处理，必须等临时结算之后。
		if resID.Valid && (r.State == StateHeld || r.State == StateUsageUnknown) {
			return fmt.Errorf("%w: reservation %s is %s; wait for provisional settlement", ErrAdjustmentInvalid, r.ID, r.State)
		}
		if a.AdjustMicros != 0 {
			if !resID.Valid {
				return fmt.Errorf("%w: item has no reservation", ErrAdjustmentInvalid)
			}
			if a.ActorKind == store.ActorPrincipal && a.ActorID == r.PrincipalID {
				return ErrSelfAdjustment
			}
			if a.AdjustMicros > 0 && r.SettledMicros > math.MaxInt64-a.AdjustMicros {
				return fmt.Errorf("%w: adjustment overflows the charge", ErrAdjustmentInvalid)
			}
			if r.SettledMicros+a.AdjustMicros < 0 {
				return fmt.Errorf("%w: adjustment would make the charge negative", ErrAdjustmentInvalid)
			}
			var ap *int
			if attemptNo.Valid {
				n := int(attemptNo.Int64)
				ap = &n
			}
			for _, acct := range r.Accounts {
				if err := l.adjust(ctx, tx, r, acct, ap, a.AdjustMicros, "item:"+a.ItemID+":adjust:"+acct, a.ActorKind, a.ActorID,
					a.Reason, a.ItemID, r.Route.Model, nowMs); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE reservations SET settled_micros = settled_micros + ?, updated_at = ? WHERE id = ?`,
				a.AdjustMicros, nowMs, r.ID); err != nil {
				return err
			}
			resolution = ResolutionAdjusted
			// 已结算或已释放的预留经运维调整后不再满足 Verify 对这两个状态的约束，转为 reconciled 按 charge 分录总额校验。
			if r.State == StateSettled || r.State == StateReleased {
				if _, err := tx.ExecContext(ctx, `UPDATE reservations SET state = 'reconciled', updated_at = ? WHERE id = ? AND state IN ('settled', 'released')`,
					nowMs, r.ID); err != nil {
					return err
				}
				state = StateReconciled
			}
		}
		details, _ := json.Marshal(map[string]any{"reason": a.Reason, "adjust_micros": a.AdjustMicros})
		res, err := tx.ExecContext(ctx, `UPDATE reconciliation_items SET status = 'resolved', resolution = ?, resolved_at = ?, resolved_by_kind = ?,
			resolved_by_id = ?, details_json = json_set(coalesce(details_json, '{}'), '$.resolution_details', json(?)), updated_at = ?
			WHERE id = ? AND status = 'open'`, resolution, nowMs, a.ActorKind, a.ActorID, string(details), nowMs, a.ItemID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrItemNotOpen
		}
		if resID.Valid && r.State == StateProvisional {
			var open int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM reconciliation_items WHERE reservation_id = ? AND kind = 'usage_unknown' AND status = 'open'`,
				r.ID).Scan(&open); err != nil {
				return err
			}
			if open == 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE reservations SET state = 'reconciled', updated_at = ? WHERE id = ? AND state = 'provisional'`,
					nowMs, r.ID); err != nil {
					return err
				}
				state = StateReconciled
			}
		}
		if a.Audit != nil {
			return a.Audit(ctx, tx, state)
		}
		return nil
	})
	return state, err
}
