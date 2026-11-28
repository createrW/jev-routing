package robot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/store"
)

// ErrAdoptionRefused 表示已有同名 VK 的配置与 grant 不一致且无法修正（KTD12）。
var ErrAdoptionRefused = errors.New("robot: existing virtual key does not match the grant and could not be corrected")

// keyPrefixLen 是保存的 Key 前缀长度（只用于展示，便于员工核对）。
const keyPrefixLen = 12

// issue 幂等地为 grant 签发 VK：确保部门 team 存在 → 创建 VK（同名 409 时校验配置后采用）→
// 记录 vk_id、哈希与前缀 → 以条件更新 WHERE status='issuing' 激活 grant。每一步可重入。
func (r *Robot) issue(ctx context.Context, grantID string) error {
	defer r.lock(grantID)()
	g, err := r.st.GrantByID(ctx, grantID)
	if err != nil {
		return err
	}
	switch g.Status {
	case "active":
		return nil
	case "revoked", "expired":
		// 签发中途被撤销或已过期：若此前已创建 VK，确保其被停用。
		return r.deactivateLocked(ctx, grantID)
	}
	if !r.now().Before(g.ExpiresAt) {
		// 到期前没签发成功：标为过期并排入停用任务。之前某次尝试可能已经按确定性名称创建了 VK
		// （创建成功但写回失败），停用任务按名称查找并停用它（KTD15）。
		expired := false
		err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
			now := store.Millis(r.now())
			res, err := tx.ExecContext(ctx, `UPDATE grants SET status = 'expired', updated_at = ? WHERE id = ? AND status = 'issuing'`, now, grantID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return nil
			}
			expired = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO outbox (id, kind, grant_id, status, next_attempt_at, created_at, updated_at)
				VALUES (?, 'revoke_vk', ?, 'pending', ?, ?, ?) ON CONFLICT(kind, grant_id) DO NOTHING`, store.NewID(), grantID, now, now, now); err != nil {
				return err
			}
			return store.InsertAudit(ctx, tx, r.now(), store.AuditEntry{ActorKind: store.ActorRobot, ActorID: ActorID,
				Action: "robot.issue.expired_before_issue", ObjectType: "grant", ObjectID: grantID, Result: store.AuditFailed,
				BeforeState: "issuing", AfterState: "expired"})
		})
		if err != nil || expired {
			return err
		}
		// 状态在这期间被别人改了：按当前状态重新处理。
		cur, err := r.st.GrantByID(ctx, grantID)
		if err != nil {
			return err
		}
		if cur.Status == "revoked" || cur.Status == "expired" {
			return r.deactivateLocked(ctx, grantID)
		}
		return nil
	}
	limit, err := r.limit(ctx, grantID)
	if err != nil {
		return err
	}
	teamID, err := r.admin.EnsureTeam(ctx, r.cfg.TeamPrefix+g.DepartmentID)
	if err != nil {
		return fmt.Errorf("ensure team: %w", err)
	}
	spec := r.spec(g, limit, teamID, true)
	vk, err := r.admin.CreateVirtualKey(ctx, spec)
	action := "robot.issue.vk_created"
	if errors.Is(err, bifrostadmin.ErrConflict) {
		vk, err = r.adopt(ctx, g, spec)
		action = "robot.issue.vk_adopted"
	}
	if err != nil {
		return err
	}
	if vk.ID == "" || vk.Value == "" {
		return fmt.Errorf("robot: Bifrost returned a virtual key without id or value")
	}
	hash := store.KeyHash(vk.Value)
	prefix := vk.Value
	if len(prefix) > keyPrefixLen {
		prefix = prefix[:keyPrefixLen]
	}
	activated := false
	err = r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE grants SET status = 'active', vk_id = ?, key_sha256 = ?, key_prefix = ?, updated_at = ?
			WHERE id = ? AND status = 'issuing'`, vk.ID, hash, prefix, store.Millis(r.now()), grantID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		activated = n == 1
		if !activated {
			return nil
		}
		return store.InsertAudit(ctx, tx, r.now(), store.AuditEntry{ActorKind: store.ActorRobot, ActorID: ActorID, Action: "robot.issue.activated",
			ObjectType: "grant", ObjectID: grantID, BeforeState: "issuing", AfterState: "active",
			Details: map[string]any{"vk_id": vk.ID, "step": action}})
	})
	if err != nil {
		return err
	}
	if activated {
		return nil
	}
	// 条件激活没有生效：重读 grant 判断原因。并发签发时 grant 已被激活为同一个 VK，属于幂等成功；
	// 期间被撤销或过期时，停用刚才创建或采用的 VK。
	cur, err := r.st.GrantByID(ctx, grantID)
	if err != nil {
		return err
	}
	if cur.Status == "active" && cur.VKID == vk.ID {
		return nil
	}
	return r.deactivateLocked(ctx, grantID)
}

// adopt 处理同名 VK 已存在：只有配置与 grant 一致，或经 PUT 改为一致后才采用。
func (r *Robot) adopt(ctx context.Context, g store.GrantInfo, spec bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error) {
	existing, found, err := r.admin.FindVirtualKeyByName(ctx, spec.Name)
	if err != nil {
		return existing, err
	}
	if !found {
		return existing, fmt.Errorf("robot: VK %s reported as existing but not found", spec.Name)
	}
	if bifrostadmin.Matches(existing, spec) {
		return existing, nil
	}
	if _, err := r.admin.UpdateVirtualKey(ctx, existing, spec); err != nil {
		return existing, fmt.Errorf("correct existing VK: %w", err)
	}
	fixed, err := r.admin.GetVirtualKey(ctx, existing.ID)
	if err != nil {
		return fixed, err
	}
	if !bifrostadmin.Matches(fixed, spec) {
		r.audit(ctx, store.AuditEntry{Action: "robot.issue.adoption_refused", ObjectType: "grant", ObjectID: g.ID, Result: store.AuditFailed,
			Reason: "existing virtual key configuration differs from the grant", Details: map[string]any{"vk_id": existing.ID}})
		return fixed, ErrAdoptionRefused
	}
	return fixed, nil
}
