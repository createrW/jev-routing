package robot

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/store"
)

// Actor 是发起操作的身份。
type Actor struct {
	Kind string
	ID   string
}

// RequestRevocation 在一个事务中把 grant 标为 revoked、写入 revoke_vk outbox 与审计（KTD12）。
// 撤销立即对新请求生效（准入事务内重查 grant）；VK 的停用由 outbox 异步完成。
// grant 已经是 revoked 或 expired 时返回 changed=false 且没有副作用。
func (r *Robot) RequestRevocation(ctx context.Context, grantID string, actor Actor, reason string) (bool, error) {
	changed := false
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		changed, err = revokeInTx(ctx, tx, r.now(), grantID, actor, reason)
		return err
	})
	return changed, err
}

// revokeInTx 在调用方事务中撤销一个签发中或有效的 grant 并排入停用任务；已撤销或已过期时返回 false。
func revokeInTx(ctx context.Context, tx *sql.Tx, at time.Time, grantID string, actor Actor, reason string) (bool, error) {
	var before string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM grants WHERE id = ?`, grantID).Scan(&before); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, store.ErrNotFound
		}
		return false, err
	}
	now := store.Millis(at)
	res, err := tx.ExecContext(ctx, `UPDATE grants SET status = 'revoked', revoked_at = ?, revoked_by_kind = ?, revoked_by_id = ?,
		revoke_reason = ?, updated_at = ? WHERE id = ? AND status IN ('issuing', 'active')`, now, actor.Kind, actor.ID, reason, now, grantID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outbox (id, kind, grant_id, status, next_attempt_at, created_at, updated_at)
		VALUES (?, 'revoke_vk', ?, 'pending', ?, ?, ?) ON CONFLICT(kind, grant_id) DO NOTHING`, store.NewID(), grantID, now, now, now); err != nil {
		return false, err
	}
	return true, store.InsertAudit(ctx, tx, at, store.AuditEntry{ActorKind: actor.Kind, ActorID: actor.ID, Action: "grant.revoke",
		ObjectType: "grant", ObjectID: grantID, BeforeState: before, AfterState: "revoked", Reason: reason})
}

// deactivate 把 grant 对应的 VK 设为 is_active=false；vk_id 为空时按确定性名称解析。可重入。
// 与 issue 一样持有按 grant 的锁：同一个 grant 的签发与停用不会交错，“先读后写”不会重复停用或重复写审计（KTD15）。
func (r *Robot) deactivate(ctx context.Context, grantID string) error {
	defer r.lock(grantID)()
	return r.deactivateLocked(ctx, grantID)
}

// deactivateLocked 是 deactivate 的主体，调用方已持有按 grant 的锁。
func (r *Robot) deactivateLocked(ctx context.Context, grantID string) error {
	g, err := r.st.GrantByID(ctx, grantID)
	if err != nil {
		return err
	}
	var vk bifrostadmin.VirtualKey
	if g.VKID != "" {
		vk, err = r.admin.GetVirtualKey(ctx, g.VKID)
		if errors.Is(err, bifrostadmin.ErrNotFound) {
			return nil
		}
	} else {
		var found bool
		vk, found, err = r.admin.FindVirtualKeyByName(ctx, VKName(grantID))
		if err == nil && !found {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if !vk.IsActive {
		return nil
	}
	if err := r.admin.SetActive(ctx, vk.ID, false); err != nil {
		return err
	}
	r.audit(ctx, store.AuditEntry{Action: "robot.revoke.vk_deactivated", ObjectType: "grant", ObjectID: grantID,
		AfterState: g.Status, Details: map[string]any{"vk_id": vk.ID}})
	return nil
}
