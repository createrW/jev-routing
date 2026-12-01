package controlplane

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"jevrouting/internal/store"
)

const maxTokenReasonBytes = 500

func canManagePrincipalToken(actor store.Principal, targetID, targetRole string) bool {
	if actor.Role == roleAdmin {
		return true
	}
	if actor.ID == targetID {
		return false
	}
	switch targetRole {
	case roleAdmin, roleDeveloper, roleFinance, roleExecutive, roleAIAdmin:
		return false
	default:
		return true
	}
}

// revokePrincipalToken 撤销指定人员的全部活跃网关 token（含环境变量静态 token 与动态签发 token），
// 并在同一事务中写 fail-closed 审计日志。
func (s *Server) revokePrincipalToken(w http.ResponseWriter, r *http.Request, p store.Principal) {
	reason, err := readReason(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if len(reason) > maxTokenReasonBytes || utf8.RuneCountInString(reason) > maxTokenReasonBytes {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "reason must be at most %d bytes", maxTokenReasonBytes))
		return
	}
	targetID := r.PathValue("id")
	now := s.d.Now()
	nowMs := store.Millis(now)
	revokedCount := 0

	err = s.d.Store.WriteTx(r.Context(), func(tx *sql.Tx) error {
		var targetRole string
		err := tx.QueryRowContext(r.Context(), `SELECT role FROM principals WHERE id = ?`, targetID).Scan(&targetRole)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		if !canManagePrincipalToken(p, targetID, targetRole) {
			return errf(http.StatusForbidden, "target_role_forbidden", "role %s cannot manage gateway tokens for target role %s", p.Role, targetRole)
		}

		// 1. 撤销已动态签发的活跃 token
		rows, err := tx.QueryContext(r.Context(), `SELECT token_sha256 FROM issued_gateway_tokens WHERE principal_id = ? AND status = 'active'`, targetID)
		if err != nil {
			return err
		}
		var hashes []string
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				rows.Close()
				return err
			}
			hashes = append(hashes, h)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		if len(hashes) > 0 {
			res, err := tx.ExecContext(r.Context(), `UPDATE issued_gateway_tokens
				SET status = 'revoked', revoked_at = ?, revoked_by = ?, revoke_reason = ?
				WHERE principal_id = ? AND status = 'active'`, nowMs, p.ID, reason, targetID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				revokedCount += int(n)
			}
			for _, h := range hashes {
				if _, err := tx.ExecContext(r.Context(), `INSERT INTO gateway_token_revocations
					(token_sha256, principal_id, revoked_at, revoked_by, reason)
					VALUES (?, ?, ?, ?, ?) ON CONFLICT(token_sha256) DO NOTHING`,
					h, targetID, nowMs, p.ID, reason); err != nil {
					return err
				}
			}
		}

		// 2. 撤销环境变量静态 token（仅保存 sha256，不泄露明文）
		if s.d.Tokens != nil {
			if staticHash, ok := s.d.Tokens.HashHex(targetID); ok {
				res, err := tx.ExecContext(r.Context(), `INSERT INTO gateway_token_revocations
					(token_sha256, principal_id, revoked_at, revoked_by, reason)
					VALUES (?, ?, ?, ?, ?) ON CONFLICT(token_sha256) DO NOTHING`,
					staticHash, targetID, nowMs, p.ID, reason)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					revokedCount += int(n)
				}
			}
		}

		return store.InsertAudit(r.Context(), tx, now, store.AuditEntry{
			ActorKind: store.ActorPrincipal, ActorID: p.ID,
			Action: "principal.token.revoke", ObjectType: "principal", ObjectID: targetID,
			AfterState: "revoked", Reason: reason,
			Details: map[string]any{"revoked_count": revokedCount},
		})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"principal_id": targetID, "revoked_count": revokedCount})
}

type issueTokenReq struct {
	Reason         string `json:"reason"`
	RevokePrevious bool   `json:"revoke_previous"`
}

// issuePrincipalToken 为指定活跃人员签发新的网关 bearer token，并写入 fail-closed 审计日志。
func (s *Server) issuePrincipalToken(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var req issueTokenReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "admin issued new gateway token"
	}
	if len(reason) > maxTokenReasonBytes || utf8.RuneCountInString(reason) > maxTokenReasonBytes {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "reason must be at most %d bytes", maxTokenReasonBytes))
		return
	}

	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		s.fail(w, r, err)
		return
	}
	plainToken := hex.EncodeToString(rawBytes)
	tokenPrefix := plainToken[:8]
	tokenHash := store.KeyHash(plainToken)
	tokenID := store.NewID()
	targetID := r.PathValue("id")
	now := s.d.Now()
	nowMs := store.Millis(now)

	err := s.d.Store.WriteTx(r.Context(), func(tx *sql.Tx) error {
		var active int
		var targetRole string
		err := tx.QueryRowContext(r.Context(), `SELECT active, role FROM principals WHERE id = ?`, targetID).Scan(&active, &targetRole)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		if !canManagePrincipalToken(p, targetID, targetRole) {
			return errf(http.StatusForbidden, "target_role_forbidden", "role %s cannot manage gateway tokens for target role %s", p.Role, targetRole)
		}
		if p.Role != roleAdmin && !req.RevokePrevious {
			return errf(http.StatusForbidden, "revoke_previous_required", "role %s must set revoke_previous=true when issuing a replacement token", p.Role)
		}
		if active != 1 {
			return errf(http.StatusConflict, "principal_inactive", "cannot issue gateway token for inactive principal")
		}

		if req.RevokePrevious {
			rows, err := tx.QueryContext(r.Context(), `SELECT token_sha256 FROM issued_gateway_tokens WHERE principal_id = ? AND status = 'active'`, targetID)
			if err != nil {
				return err
			}
			var prev []string
			for rows.Next() {
				var h string
				if err := rows.Scan(&h); err != nil {
					rows.Close()
					return err
				}
				prev = append(prev, h)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()

			if _, err := tx.ExecContext(r.Context(), `UPDATE issued_gateway_tokens
				SET status = 'revoked', revoked_at = ?, revoked_by = ?, revoke_reason = ?
				WHERE principal_id = ? AND status = 'active'`, nowMs, p.ID, reason, targetID); err != nil {
				return err
			}
			for _, h := range prev {
				if _, err := tx.ExecContext(r.Context(), `INSERT INTO gateway_token_revocations
					(token_sha256, principal_id, revoked_at, revoked_by, reason)
					VALUES (?, ?, ?, ?, ?) ON CONFLICT(token_sha256) DO NOTHING`,
					h, targetID, nowMs, p.ID, reason); err != nil {
					return err
				}
			}
			if s.d.Tokens != nil {
				if staticHash, ok := s.d.Tokens.HashHex(targetID); ok {
					if _, err := tx.ExecContext(r.Context(), `INSERT INTO gateway_token_revocations
						(token_sha256, principal_id, revoked_at, revoked_by, reason)
						VALUES (?, ?, ?, ?, ?) ON CONFLICT(token_sha256) DO NOTHING`,
						staticHash, targetID, nowMs, p.ID, reason); err != nil {
						return err
					}
				}
			}
		}

		if _, err := tx.ExecContext(r.Context(), `INSERT INTO issued_gateway_tokens
			(id, principal_id, token_prefix, token_sha256, status, created_at, created_by)
			VALUES (?, ?, ?, ?, 'active', ?, ?)`,
			tokenID, targetID, tokenPrefix, tokenHash, nowMs, p.ID); err != nil {
			return err
		}

		return store.InsertAudit(r.Context(), tx, now, store.AuditEntry{
			ActorKind: store.ActorPrincipal, ActorID: p.ID,
			Action: "principal.token.issue", ObjectType: "principal", ObjectID: targetID,
			AfterState: "active", Reason: reason,
			Details: map[string]any{"token_id": tokenID, "token_prefix": tokenPrefix, "revoke_previous": req.RevokePrevious},
		})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"token_id":     tokenID,
		"principal_id": targetID,
		"token":        plainToken,
		"token_prefix": tokenPrefix,
		"created_at":   ts(nowMs),
	})
}
