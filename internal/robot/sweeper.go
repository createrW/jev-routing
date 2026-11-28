package robot

import (
	"context"
	"database/sql"
	"errors"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/store"
)

// SweepReport 汇总一轮到期与漂移清扫。
type SweepReport struct {
	Expired        int `json:"expired"`
	Deactivated    int `json:"deactivated"`
	MissingVK      int `json:"missing_vk"`
	InactiveActive int `json:"inactive_vk_for_active_grant"`
	Errors         int `json:"errors"`
}

// ExpireGrants 把已过有效期的 issuing / active grant 标为 expired，并排入停用 VK 的 outbox 任务（KTD12）。
// 只访问数据库，可以在监听器就绪之前运行（KTD23 启动清扫）；重复运行没有副作用。
func (r *Robot) ExpireGrants(ctx context.Context) (int, error) {
	n := 0
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		now := store.Millis(r.now())
		rows, err := tx.QueryContext(ctx, `SELECT id, status FROM grants WHERE status IN ('issuing', 'active') AND expires_at <= ?`, now)
		if err != nil {
			return err
		}
		type g struct{ id, status string }
		var due []g
		for rows.Next() {
			var x g
			if err := rows.Scan(&x.id, &x.status); err != nil {
				rows.Close()
				return err
			}
			due = append(due, x)
		}
		rows.Close()
		for _, x := range due {
			res, err := tx.ExecContext(ctx, `UPDATE grants SET status = 'expired', updated_at = ? WHERE id = ? AND status = ?`, now, x.id, x.status)
			if err != nil {
				return err
			}
			if c, _ := res.RowsAffected(); c != 1 {
				continue
			}
			n++
			if _, err := tx.ExecContext(ctx, `INSERT INTO outbox (id, kind, grant_id, status, next_attempt_at, created_at, updated_at)
				VALUES (?, 'revoke_vk', ?, 'pending', ?, ?, ?) ON CONFLICT(kind, grant_id) DO NOTHING`, store.NewID(), x.id, now, now, now); err != nil {
				return err
			}
			if err := store.InsertAudit(ctx, tx, r.now(), store.AuditEntry{ActorKind: store.ActorRobot, ActorID: ActorID, Action: "robot.expire",
				ObjectType: "grant", ObjectID: x.id, BeforeState: x.status, AfterState: "expired"}); err != nil {
				return err
			}
		}
		return nil
	})
	return n, err
}

// driftPageSize 是漂移清扫每页读取的 grant 数；测试中会调小以覆盖分页。
var driftPageSize = 500

// DriftSweep 对照 grant 与 Bifrost 中的 VK（KTD12 漂移清扫）：
// 已撤销或已过期但 VK 仍为 active 的，补发停用；active grant 缺少 VK 或 VK 被停用的，只告警并写审计
// （不自动恢复，避免覆盖管理员在 Bifrost 控制台中的 break-glass 操作）。同一问题在本进程内只审计一次。
func (r *Robot) DriftSweep(ctx context.Context) (SweepReport, error) {
	var rep SweepReport
	type g struct{ id, status, vk string }
	// 按 id 游标分页遍历全部带 VK 的 grant，避免只覆盖最近更新的一批。
	cursor := ""
	for {
		// 仍有待处理撤销任务的 grant 由队列负责停用，这里跳过，避免把正常的撤销与到期误报为漂移（KTD15）。
		rows, err := r.st.R.QueryContext(ctx, `SELECT id, status, vk_id FROM grants g WHERE vk_id IS NOT NULL AND id > ?
			AND NOT EXISTS (SELECT 1 FROM outbox o WHERE o.grant_id = g.id AND o.kind = 'revoke_vk' AND o.status = 'pending')
			ORDER BY id LIMIT ?`, cursor, driftPageSize)
		if err != nil {
			return rep, err
		}
		var gs []g
		for rows.Next() {
			var x g
			if err := rows.Scan(&x.id, &x.status, &x.vk); err != nil {
				rows.Close()
				return rep, err
			}
			gs = append(gs, x)
		}
		rows.Close()
		if len(gs) == 0 {
			break
		}
		cursor = gs[len(gs)-1].id
		for _, x := range gs {
			vk, err := r.admin.GetVirtualKey(ctx, x.vk)
			missing := errors.Is(err, bifrostadmin.ErrNotFound)
			if err != nil && !missing {
				rep.Errors++
				r.warn("drift sweep: read VK of grant %s: %v", x.id, err)
				continue
			}
			switch {
			case x.status == "revoked" || x.status == "expired":
				if missing || !vk.IsActive {
					continue
				}
				if err := r.admin.SetActive(ctx, vk.ID, false); err != nil {
					rep.Errors++
					r.warn("drift sweep: deactivate VK of grant %s: %v", x.id, err)
					continue
				}
				rep.Deactivated++
				r.audit(ctx, store.AuditEntry{Action: "robot.drift.vk_deactivated", ObjectType: "grant", ObjectID: x.id, AfterState: x.status,
					Reason: "VK was active in Bifrost although the grant is " + x.status, Details: map[string]any{"vk_id": vk.ID}})
			case x.status == "active" && missing:
				rep.MissingVK++
				r.reportOnce(ctx, x.id, "robot.drift.vk_missing", "the grant is active but its VK no longer exists in Bifrost")
			case x.status == "active" && !vk.IsActive:
				rep.InactiveActive++
				r.reportOnce(ctx, x.id, "robot.drift.vk_inactive", "the grant is active but its VK is inactive in Bifrost (not reactivated automatically)")
			}
		}
		if len(gs) < driftPageSize {
			break
		}
	}
	return rep, nil
}

func (r *Robot) reportOnce(ctx context.Context, grantID, action, reason string) {
	key := action + ":" + grantID
	if _, seen := r.reported.LoadOrStore(key, true); seen {
		return
	}
	r.warn("drift sweep: grant %s: %s", grantID, reason)
	r.audit(ctx, store.AuditEntry{Action: action, ObjectType: "grant", ObjectID: grantID, Result: store.AuditFailed, Reason: reason})
}
