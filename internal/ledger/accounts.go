package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"jevrouting/internal/store"
)

// GrantAccountID 返回 grant 预算账户 id。
func GrantAccountID(grantID string) string { return "grant:" + grantID }

// DepartmentAccountID 返回部门预算账户 id。
func DepartmentAccountID(deptID string) string { return "dept:" + deptID }

// CreateGrantAccount 在调用方事务中为 grant 创建预算账户（签发事务内调用）。limitMicros 为 nil 表示不设上限：
// v0.3 的默认 Key 与申请所得的 Key 都不设上限，每日额度是按人封顶的唯一手段（KTD5）。
func CreateGrantAccount(ctx context.Context, tx *sql.Tx, grantID string, limitMicros *int64, nowMillis int64) error {
	var limit any
	if limitMicros != nil {
		if *limitMicros < 0 {
			return fmt.Errorf("ledger: negative grant limit")
		}
		limit = *limitMicros
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at)
		VALUES (?, 'grant', ?, ?, ?, ?)`, GrantAccountID(grantID), grantID, limit, nowMillis, nowMillis)
	return err
}

func scanAccount(row interface{ Scan(...any) error }) (AccountBalance, error) {
	var b AccountBalance
	var limit sql.NullInt64
	if err := row.Scan(&b.ID, &limit, &b.HeldMicros, &b.SettledMicros, &b.ExcessMicros); err != nil {
		return b, err
	}
	if limit.Valid {
		v := limit.Int64
		b.LimitMicros = &v
	}
	return b, nil
}

const accountCols = `id, limit_micros, held_micros, settled_micros, excess_micros`

// loadPathAccounts 返回准入路径上的账户：grant 账户必须存在；部门账户存在时一并纳入（无部门或未设上限时不纳入）。
func loadPathAccounts(ctx context.Context, tx *sql.Tx, grantID, deptID string) ([]AccountBalance, error) {
	g, err := scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM budget_accounts WHERE id = ?`, GrantAccountID(grantID)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("ledger: budget account for grant %s is missing", grantID)
	}
	if err != nil {
		return nil, err
	}
	out := []AccountBalance{g}
	if deptID == "" {
		return out, nil
	}
	d, err := scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM budget_accounts WHERE id = ?`, DepartmentAccountID(deptID)))
	switch {
	case err == nil:
		out = append(out, d)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	return out, nil
}

// fits 实现准入条件：每个有上限的账户都满足 settled + held + W ≤ limit。
// 不扣除 excess，使已记录的 overrun 阻止后续准入直到重新有余量；它蕴含数据库约束
// settled − excess + held + W ≤ limit（excess ≥ 0）。
func firstNotFitting(accounts []AccountBalance, w int64) *AccountBalance {
	for i := range accounts {
		a := &accounts[i]
		if a.LimitMicros != nil && a.SettledMicros+a.HeldMicros+w > *a.LimitMicros {
			return a
		}
	}
	return nil
}

// entry 是一条分录；applyEntry 同时写分录并按相同增量更新账户余额，保证余额恒等于分录之和。
type entry struct {
	IdemKey              string
	AccountID            string
	ReservationID        string
	AttemptNo            *int
	Kind                 string
	Amount               int64
	HeldDelta            int64
	SettledDelta         int64
	ExcessDelta          int64
	ActorKind            string
	ActorID              string
	Reason               string
	ReconciliationItemID string
	DepartmentID         string
	GrantID              string
	Model                string
}

func applyEntry(ctx context.Context, tx *sql.Tx, e entry, nowMillis int64) error {
	var attempt any
	if e.AttemptNo != nil {
		attempt = *e.AttemptNo
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_entries
		(idem_key, account_id, reservation_id, attempt_no, kind, amount_micros, held_delta_micros, settled_delta_micros, excess_delta_micros,
		 actor_kind, actor_id, reason, reconciliation_item_id, department_id, grant_id, model, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.IdemKey, e.AccountID, nullStr(e.ReservationID), attempt, e.Kind, e.Amount, e.HeldDelta, e.SettledDelta, e.ExcessDelta,
		e.ActorKind, e.ActorID, nullStr(e.Reason), nullStr(e.ReconciliationItemID), e.DepartmentID, nullStr(e.GrantID), nullStr(e.Model), nowMillis); err != nil {
		return fmt.Errorf("ledger entry %s: %w", e.IdemKey, err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE budget_accounts SET held_micros = held_micros + ?, settled_micros = settled_micros + ?,
		excess_micros = excess_micros + ?, updated_at = ? WHERE id = ?`, e.HeldDelta, e.SettledDelta, e.ExcessDelta, nowMillis, e.AccountID)
	if err != nil {
		return fmt.Errorf("apply %s to %s: %w", e.IdemKey, e.AccountID, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("ledger: account %s not found", e.AccountID)
	}
	return nil
}

// Balance 读取账户余额。
func (l *Ledger) Balance(ctx context.Context, accountID string) (AccountBalance, error) {
	b, err := scanAccount(l.st.R.QueryRowContext(ctx, `SELECT `+accountCols+` FROM budget_accounts WHERE id = ?`, accountID))
	if errors.Is(err, sql.ErrNoRows) {
		return b, store.ErrNotFound
	}
	return b, err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SyncDepartmentAccounts 按配置创建或更新部门预算账户（加固阶段的部门上限）：
// 有上限的部门确保账户存在且上限一致；上限置空时改为不限（账户保留，历史分录不变）。
// 新上限低于该账户已用额度（settled − excess + held）时按已用额度钳制并返回警告，因为数据库约束不允许上限低于已用。
// 部门账户只约束创建之后准入的请求；之前的请求不在其 accounts_json 中。
func (l *Ledger) SyncDepartmentAccounts(ctx context.Context, limits map[string]*int64) ([]string, error) {
	var warnings []string
	err := l.st.WriteTx(ctx, func(tx *sql.Tx) error {
		now := store.Millis(l.now())
		for dept, limit := range limits {
			id := DepartmentAccountID(dept)
			b, err := scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM budget_accounts WHERE id = ?`, id))
			switch {
			case errors.Is(err, sql.ErrNoRows):
				if limit == nil {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at)
					VALUES (?, 'department', ?, ?, ?, ?)`, id, dept, *limit, now, now); err != nil {
					return err
				}
				continue
			case err != nil:
				return err
			}
			var want any
			if limit != nil {
				v := *limit
				if used := b.SettledMicros - b.ExcessMicros + b.HeldMicros; v < used {
					warnings = append(warnings, fmt.Sprintf("department %s budget limit %d is below its current usage %d; using %d", dept, v, used, used))
					v = used
				}
				want = v
			}
			if _, err := tx.ExecContext(ctx, `UPDATE budget_accounts SET limit_micros = ?, updated_at = ? WHERE id = ?`, want, now, id); err != nil {
				return err
			}
		}
		return nil
	})
	return warnings, err
}
