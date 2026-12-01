package robot

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"jevrouting/internal/store"
)

// 查看 Key 的类型化错误（计划 003 的 KTD6）。
var (
	ErrGrantNotActive = errors.New("robot: grant is not active")
)

// RevealLimitedError 表示这个人查看 Key 太频繁；RetryAfter 供 429 的 Retry-After 使用。
type RevealLimitedError struct{ RetryAfter time.Duration }

func (e *RevealLimitedError) Error() string {
	return fmt.Sprintf("robot: too many key reveals, retry after %s", e.RetryAfter)
}

// Reveal 让 Key 的所有者查看自己的 Key，次数不限（计划 003 的 KTD6，用“只给所有者、每次审计、按人限频、明文不落库”
// 代替 v0.2 的“只显示一次”）：
//   - 只有所有者本人（且仍在组织中）能看，其他任何人（包括 AI 管理员）都得到 ErrNotFound，不暴露 Key 是否存在；
//   - 每人每分钟最多 RevealPerMinute 次，超出返回 *RevealLimitedError；
//   - 每次都实时从 Bifrost 读取并与库中的哈希比对，成功、失败与非活跃都写审计 grant.reveal；
//     被限频的拒绝每人每分钟只记一条：令牌桶只限制放行次数，若每次拒绝都写审计，持令牌者循环请求就能无界撑大审计表、
//     并与网关准入争用写锁（评审 #9）；
//   - 明文只经内存返回，从不落库、不进日志、不进幂等存储。
func (r *Robot) Reveal(ctx context.Context, grantID, principalID string) (string, error) {
	var vkID, hash, status string
	var expiresAt int64
	var active int
	err := r.st.R.QueryRowContext(ctx, `SELECT g.status, coalesce(g.vk_id, ''), coalesce(g.key_sha256, ''), g.expires_at, p.active
		FROM grants g JOIN principals p ON p.id = g.principal_id WHERE g.id = ? AND g.principal_id = ?`, grantID, principalID).
		Scan(&status, &vkID, &hash, &expiresAt, &active)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && active != 1) {
		return "", store.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if ok, wait := r.reveals.Allow(principalID); !ok {
		if first, _ := r.revealDenials.Allow(principalID); first {
			if err := r.revealAudit(ctx, grantID, principalID, store.AuditDenied, "rate limited; further refusals within a minute are not recorded"); err != nil {
				r.warn("audit grant.reveal denied %s: %v", grantID, err)
			}
		}
		return "", &RevealLimitedError{RetryAfter: wait}
	}
	if status != "active" || !r.now().Before(store.FromMillis(expiresAt)) {
		if err := r.revealAudit(ctx, grantID, principalID, store.AuditDenied, "grant is not active"); err != nil {
			r.warn("audit grant.reveal denied %s: %v", grantID, err)
		}
		return "", ErrGrantNotActive
	}
	value, err := r.readAndVerify(ctx, vkID, hash)
	if err != nil {
		if aerr := r.revealAudit(ctx, grantID, principalID, store.AuditFailed, "key read failed"); aerr != nil {
			r.warn("audit grant.reveal failed %s: %v", grantID, aerr)
		}
		return "", err
	}
	// 敏感操作审计 fail-closed：无法记录审计时拒绝返回明文 Key。
	if err := r.revealAudit(ctx, grantID, principalID, store.AuditOK, ""); err != nil {
		return "", fmt.Errorf("audit reveal %s: %w", grantID, err)
	}
	return value, nil
}

func (r *Robot) revealAudit(ctx context.Context, grantID, principalID, result, reason string) error {
	// 审计不受调用方取消的影响：客户端断开时也要留下“看过”的记录。
	return r.auditErr(context.WithoutCancel(ctx), store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: principalID, Action: "grant.reveal",
		ObjectType: "grant", ObjectID: grantID, Result: result, Reason: reason})
}

func (r *Robot) readAndVerify(ctx context.Context, vkID, wantHash string) (string, error) {
	if vkID == "" {
		return "", fmt.Errorf("robot: grant has no virtual key yet")
	}
	vk, err := r.admin.GetVirtualKey(ctx, vkID)
	if err != nil {
		return "", fmt.Errorf("read virtual key: %w", err)
	}
	if vk.Value == "" {
		return "", fmt.Errorf("robot: Bifrost did not return the key value")
	}
	if subtle.ConstantTimeCompare([]byte(store.KeyHash(vk.Value)), []byte(wantHash)) != 1 {
		return "", fmt.Errorf("robot: Bifrost key value does not match the recorded hash")
	}
	return vk.Value, nil
}

// RevealHistory 是一个 Key 最近被查看的记录（“我的 AI”页面展示，用来发现令牌泄漏后的异常查看，KTD6）。
type RevealHistory struct {
	LastRevealedAt *time.Time `json:"last_revealed_at"`
	Count7d        int        `json:"count_7d"`
}

// RevealHistories 返回若干 Key 最近一次成功查看的时间与近 7 天的成功次数（只读，按审计统计）。
func (r *Robot) RevealHistories(ctx context.Context, grantIDs []string) (map[string]RevealHistory, error) {
	out := make(map[string]RevealHistory, len(grantIDs))
	since := store.Millis(r.now().Add(-7 * 24 * time.Hour))
	for _, id := range grantIDs {
		var last sql.NullInt64
		var n int
		if err := r.st.R.QueryRowContext(ctx, `SELECT max(at), count(CASE WHEN at >= ? THEN 1 END) FROM audit_log
			WHERE object_type = 'grant' AND object_id = ? AND action = 'grant.reveal' AND result = 'ok'`, since, id).Scan(&last, &n); err != nil {
			return nil, err
		}
		h := RevealHistory{Count7d: n}
		if last.Valid {
			t := store.FromMillis(last.Int64)
			h.LastRevealedAt = &t
		}
		out[id] = h
	}
	return out, nil
}
