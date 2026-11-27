package robot

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"jevrouting/internal/store"
)

// 领取协议的类型化错误（KTD12）。
var (
	ErrAlreadyRevealed  = errors.New("robot: key has already been revealed")
	ErrRevealInProgress = errors.New("robot: another reveal is in progress")
	ErrGrantNotActive   = errors.New("robot: grant is not active")
	ErrNotApplicant     = errors.New("robot: only the active applicant can reveal the key")
)

// Reveal 执行领取协议：以条件更新占位（revealing，带超时）→ 实时向 Bifrost 读取明文并核对哈希 →
// 提交为 revealed；读取失败或哈希不符时回滚占位，申请人可以重试。明文只经内存返回，从不落库或写日志。
func (r *Robot) Reveal(ctx context.Context, grantID, principalID string) (string, error) {
	var vkID, hash string
	// 拒绝结果不能在事务内返回错误，否则 denied 审计会随回滚丢失；改为提交后再返回。
	var denied error
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var status, owner, state string
		var claimedAt sql.NullInt64
		var active int
		var expiresAt int64
		err := tx.QueryRowContext(ctx, `SELECT g.status, g.principal_id, g.reveal_state, coalesce(g.vk_id, ''), coalesce(g.key_sha256, ''),
			g.reveal_claimed_at, g.expires_at, p.active FROM grants g JOIN principals p ON p.id = g.principal_id WHERE g.id = ?`, grantID).
			Scan(&status, &owner, &state, &vkID, &hash, &claimedAt, &expiresAt, &active)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		deny := func(reason string, e error) error {
			_ = store.InsertAudit(ctx, tx, r.now(), store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: principalID, Action: "grant.reveal",
				ObjectType: "grant", ObjectID: grantID, Result: store.AuditDenied, Reason: reason})
			denied = e
			return nil
		}
		switch {
		case owner != principalID || active != 1:
			return store.ErrNotFound // 对非申请人不暴露 grant 是否存在
		case status != "active" || !r.now().Before(store.FromMillis(expiresAt)):
			return deny("grant is not active", ErrGrantNotActive)
		case state == "revealed":
			return deny("already revealed", ErrAlreadyRevealed)
		case state == "revealing" && claimedAt.Valid && r.now().Sub(store.FromMillis(claimedAt.Int64)) < r.cfg.RevealClaimTimeout:
			return ErrRevealInProgress
		}
		now := store.Millis(r.now())
		res, err := tx.ExecContext(ctx, `UPDATE grants SET reveal_state = 'revealing', reveal_claimed_at = ?, updated_at = ?
			WHERE id = ? AND reveal_state = ?`, now, now, grantID, state)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrRevealInProgress
		}
		return store.InsertAudit(ctx, tx, r.now(), store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: principalID, Action: "grant.reveal.claimed",
			ObjectType: "grant", ObjectID: grantID, BeforeState: state, AfterState: "revealing"})
	})
	if err != nil {
		return "", err
	}
	if denied != nil {
		return "", denied
	}
	value, err := r.readAndVerify(ctx, vkID, hash)
	if err != nil {
		r.rollbackClaim(ctx, grantID, principalID, err)
		return "", err
	}
	err = r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		now := store.Millis(r.now())
		res, err := tx.ExecContext(ctx, `UPDATE grants SET reveal_state = 'revealed', revealed_at = ?, updated_at = ?
			WHERE id = ? AND reveal_state = 'revealing'`, now, now, grantID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrRevealInProgress
		}
		return store.InsertAudit(ctx, tx, r.now(), store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: principalID, Action: "grant.reveal",
			ObjectType: "grant", ObjectID: grantID, BeforeState: "revealing", AfterState: "revealed"})
	})
	if err != nil {
		return "", err
	}
	return value, nil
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
	sum := sha256.Sum256([]byte(vk.Value))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(wantHash)) != 1 {
		return "", fmt.Errorf("robot: Bifrost key value does not match the recorded hash")
	}
	return vk.Value, nil
}

func (r *Robot) rollbackClaim(ctx context.Context, grantID, principalID string, cause error) {
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		now := store.Millis(r.now())
		if _, err := tx.ExecContext(ctx, `UPDATE grants SET reveal_state = 'unrevealed', reveal_claimed_at = NULL, updated_at = ?
			WHERE id = ? AND reveal_state = 'revealing'`, now, grantID); err != nil {
			return err
		}
		return store.InsertAudit(ctx, tx, r.now(), store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: principalID, Action: "grant.reveal",
			ObjectType: "grant", ObjectID: grantID, Result: store.AuditFailed, BeforeState: "revealing", AfterState: "unrevealed",
			Reason: "key read failed"})
	})
	if err != nil {
		r.warn("rollback reveal claim for %s after %v: %v", grantID, cause, err)
	}
}

// ResetReveal 由运维把 active grant 的领取状态重置为 unrevealed（带审计），申请人可以再领取一次。
// 已经是 unrevealed 时返回 changed=false 且没有副作用。
func (r *Robot) ResetReveal(ctx context.Context, grantID string, actor Actor, reason string) (bool, error) {
	changed := false
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var status, state string
		err := tx.QueryRowContext(ctx, `SELECT status, reveal_state FROM grants WHERE id = ?`, grantID).Scan(&status, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != "active" {
			return ErrGrantNotActive
		}
		if state == "unrevealed" {
			return nil
		}
		now := store.Millis(r.now())
		if _, err := tx.ExecContext(ctx, `UPDATE grants SET reveal_state = 'unrevealed', reveal_claimed_at = NULL, revealed_at = NULL, updated_at = ?
			WHERE id = ? AND reveal_state = ?`, now, grantID, state); err != nil {
			return err
		}
		changed = true
		return store.InsertAudit(ctx, tx, r.now(), store.AuditEntry{ActorKind: actor.Kind, ActorID: actor.ID, Action: "grant.reset_reveal",
			ObjectType: "grant", ObjectID: grantID, BeforeState: state, AfterState: "unrevealed", Reason: reason})
	})
	return changed, err
}
