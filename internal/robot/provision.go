package robot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"jevrouting/internal/store"
)

// 自动开通与回收（计划 003 的 KTD5）。
//
// 每个“有效、属于部门、未被停用”的人员恰好有一个签发中或有效的默认 Key：缺少时开通程序排入签发（同一事务写 grant、
// 不设上限的授权账户与签发任务），到期或被单独撤销后下一轮换发；人员被移除、停用、失去部门或换了部门时，回收程序撤销
// 他名下全部签发中与有效的 Key。两者在启动时（只写数据库）与每个清扫周期运行，都是幂等的；
// “每人最多一个存活的默认 Key”的部分唯一索引兜底并发。

// ProvisionConfig 是默认 Key 的策略。
type ProvisionConfig struct {
	// DefaultModels 是默认 Key 的模型范围；为空表示不自动开通。
	DefaultModels []string
	// DefaultValidity 是默认 Key 的有效期。
	DefaultValidity time.Duration
	// BudgetPolicy 是额度不足时是否降档（downgrade / reject）。
	BudgetPolicy string
	// BatchSize 是每轮最多开通的人数（默认 50），避免一次大事务长时间持有写锁。
	BatchSize int
}

// 开通与回收在审计里的身份。
const (
	ActorProvisioner = "provisioner"
	ActorDirectory   = "directory"
)

// ProvisionReport 汇总一轮开通与回收。
type ProvisionReport struct {
	Issued  []string `json:"issued"`  // 排入签发的默认 Key（grant id）
	Revoked []string `json:"revoked"` // 回收的 Key（grant id）
}

// Provision 先回收不该再有 Key 的人员名下的 Key，再为缺少默认 Key 的 AI 用户排入签发。
func (r *Robot) Provision(ctx context.Context) (ProvisionReport, error) {
	var rep ProvisionReport
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		revoked, err := r.reclaimInTx(ctx, tx, "")
		if err != nil {
			return err
		}
		issued, err := r.provisionInTx(ctx, tx, "")
		rep.Revoked, rep.Issued = revoked, issued
		return err
	})
	if err != nil {
		return ProvisionReport{}, err
	}
	return rep, nil
}

// ProvisionPrincipal 只为一个人做回收与开通（AI 管理员撤销默认 Key 或重新开通之后立即换发）。
func (r *Robot) ProvisionPrincipal(ctx context.Context, principalID string) (ProvisionReport, error) {
	var rep ProvisionReport
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		revoked, err := r.reclaimInTx(ctx, tx, principalID)
		if err != nil {
			return err
		}
		issued, err := r.provisionInTx(ctx, tx, principalID)
		rep.Revoked, rep.Issued = revoked, issued
		return err
	})
	if err != nil {
		return ProvisionReport{}, err
	}
	return rep, nil
}

// reclaimInTx 撤销不该再有 Key 的人员名下全部签发中与有效的 Key：已移除（inactive）、被停用、不再属于部门，
// 或 Key 归属的部门与人员现在的部门不同（换部门后按新部门重新开通）。principalID 非空时只处理这个人。
func (r *Robot) reclaimInTx(ctx context.Context, tx *sql.Tx, principalID string) ([]string, error) {
	q := `SELECT g.id, CASE
			WHEN p.active = 0 THEN 'removed from the organisation'
			WHEN p.ai_suspended = 1 THEN 'AI access suspended'
			WHEN p.department_id IS NULL THEN 'no longer a member of a department'
			ELSE 'moved to another department' END
		FROM grants g JOIN principals p ON p.id = g.principal_id
		WHERE g.status IN ('issuing', 'active')
		  AND (p.active = 0 OR p.ai_suspended = 1 OR p.department_id IS NULL OR p.department_id <> g.department_id)`
	args := []any{}
	if principalID != "" {
		q += ` AND g.principal_id = ?`
		args = append(args, principalID)
	}
	rows, err := tx.QueryContext(ctx, q+` ORDER BY g.id`, args...)
	if err != nil {
		return nil, err
	}
	type due struct{ id, reason string }
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.id, &d.reason); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	var out []string
	for _, d := range list {
		changed, err := revokeInTx(ctx, tx, r.now(), d.id, Actor{Kind: store.ActorSystem, ID: ActorDirectory}, d.reason)
		if err != nil {
			return nil, err
		}
		if changed {
			out = append(out, d.id)
		}
	}
	return out, nil
}

// provisionInTx 为缺少存活默认 Key 的 AI 用户排入签发（每轮最多 BatchSize 人）。principalID 非空时只处理这个人。
func (r *Robot) provisionInTx(ctx context.Context, tx *sql.Tx, principalID string) ([]string, error) {
	pc := r.cfg.Provision
	if len(pc.DefaultModels) == 0 || pc.DefaultValidity <= 0 {
		return nil, nil
	}
	batch := pc.BatchSize
	if batch <= 0 {
		batch = 50
	}
	q := `SELECT p.id, p.department_id,
			(SELECT g.id FROM grants g WHERE g.principal_id = p.id AND g.kind = 'default' ORDER BY g.created_at DESC, g.id DESC LIMIT 1)
		FROM principals p
		WHERE p.active = 1 AND p.ai_suspended = 0 AND p.department_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM grants g WHERE g.principal_id = p.id AND g.kind = 'default' AND g.status IN ('issuing', 'active'))`
	args := []any{}
	if principalID != "" {
		q += ` AND p.id = ?`
		args = append(args, principalID)
	}
	rows, err := tx.QueryContext(ctx, q+` ORDER BY p.id LIMIT ?`, append(args, batch)...)
	if err != nil {
		return nil, err
	}
	type due struct {
		principal, dept string
		previous        sql.NullString
	}
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.principal, &d.dept, &d.previous); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	now := r.now()
	policy := pc.BudgetPolicy
	if policy == "" {
		policy = "downgrade"
	}
	var out []string
	for _, d := range list {
		id := store.NewID()
		err := EnqueueIssue(ctx, tx, NewGrant{ID: id, Kind: KindDefault, RotatedFrom: d.previous.String, PrincipalID: d.principal,
			DepartmentID: d.dept, Models: pc.DefaultModels, BudgetPolicy: policy, ExpiresAt: now.Add(pc.DefaultValidity)}, now)
		if store.IsUnique(err) {
			// 并发的开通程序已经为这个人排入了默认 Key（部分唯一索引兜底）。
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("provision default key for %s: %w", d.principal, err)
		}
		details := map[string]any{"models": pc.DefaultModels, "expires_at": now.Add(pc.DefaultValidity).Format(time.RFC3339)}
		if d.previous.Valid {
			details["replaces"] = d.previous.String
		}
		if err := store.InsertAudit(ctx, tx, now, store.AuditEntry{ActorKind: store.ActorSystem, ActorID: ActorProvisioner,
			Action: "provision.default_key", ObjectType: "grant", ObjectID: id, AfterState: "issuing",
			Reason: "default key for " + d.principal, Details: details}); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

// ErrNotAIUser 表示人员不是 AI 用户（无效或不属于部门），不能重新开通。
var ErrNotAIUser = errors.New("robot: the principal is not an active member of a department")

// SuspendResult 是一次停用的结果。
type SuspendResult struct {
	Changed bool     `json:"changed"`
	Revoked []string `json:"revoked"`
}

// Suspend 停用一个人的 AI 使用权（AI 管理员操作，R18、AE7）：在一个事务里置人员为停用、撤销他名下全部签发中与有效的 Key、
// 写审计。之后的开通程序不再为他签发。已经停用时 Changed=false 且没有副作用。调用方随后对 Revoked 逐个 RevokeNow。
func (r *Robot) Suspend(ctx context.Context, principalID string, actor Actor, reason string) (SuspendResult, error) {
	var out SuspendResult
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		now := r.now()
		res, err := tx.ExecContext(ctx, `UPDATE principals SET ai_suspended = 1, suspended_at = ?, suspended_by = ?, suspended_reason = ?, updated_at = ?
			WHERE id = ? AND ai_suspended = 0`, store.Millis(now), actor.ID, reason, store.Millis(now), principalID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM principals WHERE id = ?`, principalID).Scan(&exists); err != nil {
				return err
			}
			if exists == 0 {
				return store.ErrNotFound
			}
			return nil
		}
		out.Changed = true
		if err := store.InsertAudit(ctx, tx, now, store.AuditEntry{ActorKind: actor.Kind, ActorID: actor.ID, Action: "principal.suspend",
			ObjectType: "principal", ObjectID: principalID, BeforeState: "enabled", AfterState: "suspended", Reason: reason}); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM grants WHERE principal_id = ? AND status IN ('issuing', 'active') ORDER BY id`, principalID)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, id := range ids {
			changed, err := revokeInTx(ctx, tx, now, id, actor, "AI access suspended: "+reason)
			if err != nil {
				return err
			}
			if changed {
				out.Revoked = append(out.Revoked, id)
			}
		}
		return nil
	})
	return out, err
}

// Reprovision 解除停用并立即排入默认 Key 的签发（AI 管理员操作，AE7）。人员不是 AI 用户时返回 ErrNotAIUser；
// 没有停用时也会补开通（缺少默认 Key 的话）。返回新排入的 grant（可能为空）。调用方随后 IssueNow。
func (r *Robot) Reprovision(ctx context.Context, principalID string, actor Actor, reason string) ([]string, error) {
	var issued []string
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var active, suspended int
		var dept sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT active, ai_suspended, department_id FROM principals WHERE id = ?`, principalID).Scan(&active, &suspended, &dept)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		if active != 1 || !dept.Valid {
			return ErrNotAIUser
		}
		now := r.now()
		if suspended == 1 {
			if _, err := tx.ExecContext(ctx, `UPDATE principals SET ai_suspended = 0, suspended_at = NULL, suspended_by = NULL, suspended_reason = NULL,
				updated_at = ? WHERE id = ?`, store.Millis(now), principalID); err != nil {
				return err
			}
		}
		if err := store.InsertAudit(ctx, tx, now, store.AuditEntry{ActorKind: actor.Kind, ActorID: actor.ID, Action: "principal.reprovision",
			ObjectType: "principal", ObjectID: principalID, BeforeState: map[bool]string{true: "suspended", false: "enabled"}[suspended == 1],
			AfterState: "enabled", Reason: reason}); err != nil {
			return err
		}
		issued, err = r.provisionInTx(ctx, tx, principalID)
		return err
	})
	return issued, err
}
