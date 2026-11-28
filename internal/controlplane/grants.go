package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"jevrouting/internal/robot"
	"jevrouting/internal/store"
)

type budgetView struct {
	LimitMicros     int64 `json:"limit_micros"`
	SettledMicros   int64 `json:"settled_micros"`
	HeldMicros      int64 `json:"held_micros"`
	ExcessMicros    int64 `json:"excess_micros"`
	RemainingMicros int64 `json:"remaining_micros"`
}

type grantView struct {
	ID               string     `json:"id"`
	ApplicationID    string     `json:"application_id"`
	PrincipalID      string     `json:"principal_id"`
	DepartmentID     string     `json:"department_id"`
	Models           []string   `json:"models"`
	BudgetPolicy     string     `json:"budget_policy"`
	StrategyOverride bool       `json:"allow_strategy_override"`
	Status           string     `json:"status"`
	EffectiveStatus  string     `json:"effective_status"`
	ExpiresAt        string     `json:"expires_at"`
	KeyPrefix        *string    `json:"key_prefix"`
	RevealState      string     `json:"reveal_state"`
	RevealedAt       *string    `json:"revealed_at"`
	RevokedAt        *string    `json:"revoked_at"`
	RevokeReason     *string    `json:"revoke_reason"`
	CreatedAt        string     `json:"created_at"`
	VKName           string     `json:"vk_name"`
	VKID             *string    `json:"vk_id,omitempty"` // 仅 ops / admin
	Budget           budgetView `json:"budget"`
}

const grantSelect = `SELECT g.id, g.application_id, g.principal_id, g.department_id, g.models_json, g.budget_policy, g.allow_strategy_override, g.status, g.expires_at,
	g.key_prefix, g.reveal_state, g.revealed_at, g.revoked_at, g.revoke_reason, g.created_at, g.vk_name, g.vk_id,
	coalesce(b.limit_micros, 0), b.settled_micros, b.held_micros, b.excess_micros
	FROM grants g JOIN budget_accounts b ON b.id = 'grant:' || g.id`

func (s *Server) scanGrant(row rowScanner, p store.Principal) (grantView, error) {
	var v grantView
	var modelsJSON string
	var expires, created int64
	var prefix, revokeReason, vkID sql.NullString
	var revealed, revoked sql.NullInt64
	var override int
	if err := row.Scan(&v.ID, &v.ApplicationID, &v.PrincipalID, &v.DepartmentID, &modelsJSON, &v.BudgetPolicy, &override, &v.Status, &expires,
		&prefix, &v.RevealState, &revealed, &revoked, &revokeReason, &created, &v.VKName, &vkID,
		&v.Budget.LimitMicros, &v.Budget.SettledMicros, &v.Budget.HeldMicros, &v.Budget.ExcessMicros); err != nil {
		return v, err
	}
	if err := json.Unmarshal([]byte(modelsJSON), &v.Models); err != nil {
		return v, err
	}
	v.ExpiresAt, v.CreatedAt, v.StrategyOverride = ts(expires), ts(created), override == 1
	v.EffectiveStatus = v.Status
	if v.Status == "active" && !s.d.Now().Before(store.FromMillis(expires)) {
		v.EffectiveStatus = "expired"
	}
	if prefix.Valid {
		v.KeyPrefix = &prefix.String
	}
	if revealed.Valid {
		v.RevealedAt = tsPtr(&revealed.Int64)
	}
	if revoked.Valid {
		v.RevokedAt = tsPtr(&revoked.Int64)
	}
	if revokeReason.Valid {
		v.RevokeReason = &revokeReason.String
	}
	if vkID.Valid && canSeeBifrostLogs(p) {
		v.VKID = &vkID.String
	}
	// 剩余额度按准入定义计算：limit − settled − held（KTD5 的严格准入不扣回 excess）。
	v.Budget.RemainingMicros = max(v.Budget.LimitMicros-v.Budget.SettledMicros-v.Budget.HeldMicros, 0)
	return v, nil
}

func (s *Server) loadGrant(ctx context.Context, id string, p store.Principal) (grantView, error) {
	v, err := s.scanGrant(s.d.Store.R.QueryRowContext(ctx, grantSelect+` WHERE g.id = ?`, id), p)
	if errors.Is(err, sql.ErrNoRows) {
		return v, store.ErrNotFound
	}
	return v, err
}

func (s *Server) listGrants(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var wh where
	if !requestScopeOf(p).apply(&wh, "g.principal_id", "", "g.department_id") {
		s.fail(w, r, errNoScope)
		return
	}
	pg, err := parsePage(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if st := r.URL.Query().Get("status"); st != "" {
		wh.add("g.status = ?", st)
	}
	if pg.Cursor != "" {
		wh.add("g.id < ?", pg.Cursor)
	}
	rows, err := s.d.Store.R.QueryContext(r.Context(), grantSelect+wh.sql()+` ORDER BY g.id DESC LIMIT ?`, append(wh.args, pg.Limit+1)...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rows.Close()
	items := []grantView{}
	for rows.Next() {
		v, err := s.scanGrant(rows, p)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, paged(items, pg.Limit, func(v grantView) string { return v.ID }))
}

func (s *Server) getGrant(w http.ResponseWriter, r *http.Request, p store.Principal) {
	v, err := s.loadGrant(r.Context(), r.PathValue("id"), p)
	if err == nil && !s.ownerVisible(r.Context(), requestScopeOf(p), v.PrincipalID, v.DepartmentID) {
		err = store.ErrNotFound
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// revealGrant 让 Key 的所有者查看自己的 Key，次数不限（计划 003 的 KTD6）：只给所有者、每次审计、按人限频；
// 明文只经内存，不进日志与幂等存储（路由注册时排除了幂等），响应带 no-store。
func (s *Server) revealGrant(w http.ResponseWriter, r *http.Request, p store.Principal) {
	id := r.PathValue("id")
	key, err := s.d.Robot.Reveal(r.Context(), id, p.ID)
	var limited *robot.RevealLimitedError
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		s.fail(w, r, errNotFound)
		return
	case errors.As(err, &limited):
		w.Header().Set("Retry-After", strconv.Itoa(int(limited.RetryAfter.Seconds())))
		s.fail(w, r, errf(http.StatusTooManyRequests, "rate_limited", "too many key reveals; retry in %d seconds", int(limited.RetryAfter.Seconds())))
		return
	case errors.Is(err, robot.ErrGrantNotActive):
		s.fail(w, r, errf(http.StatusConflict, "grant_not_active", "the key is not active"))
		return
	default:
		s.warn("reveal of grant %s failed: %v", id, err)
		s.fail(w, r, errf(http.StatusBadGateway, "bifrost_unavailable", "the key could not be read from the gateway; retry later"))
		return
	}
	prefix := key
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	writeJSON(w, http.StatusOK, map[string]string{"grant_id": id, "key": key, "key_prefix": prefix})
}

type revokeReq struct {
	Reason string `json:"reason"`
}

func (s *Server) revokeGrant(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var req revokeReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if n := utf8.RuneCountInString(req.Reason); n == 0 || n > maxCommentChars {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "reason is required (at most %d characters)", maxCommentChars))
		return
	}
	id := r.PathValue("id")
	changed, err := s.d.Robot.RequestRevocation(r.Context(), id, robot.Actor{Kind: store.ActorPrincipal, ID: p.ID}, req.Reason)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if changed {
		// 撤销已对新请求生效；VK 停用先同步尝试一次，失败由 outbox 重试。
		if err := s.d.Robot.RevokeNow(r.Context(), id); err != nil {
			s.warn("synchronous VK deactivation for grant %s failed, the robot will retry: %v", id, err)
		}
	}
	g, err := s.loadGrant(r.Context(), id, p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grant": g, "changed": changed})
}
