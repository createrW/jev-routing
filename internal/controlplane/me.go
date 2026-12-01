package controlplane

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"jevrouting/internal/store"
)

const maxCommentChars = 2000

type rowScanner interface{ Scan(...any) error }

// paged 截断到 limit 并给出下一页游标。
func paged[T any](items []T, limit int, id func(T) string) map[string]any {
	out := map[string]any{"items": items, "next_cursor": nil}
	if len(items) > limit {
		out["items"] = items[:limit]
		out["next_cursor"] = id(items[limit-1])
	}
	return out
}

// me 返回当前人员、所属部门与团队的名字、企业时区，以及能力集合（控制台据此生成导航，KTD3）。
func (s *Server) me(w http.ResponseWriter, r *http.Request, p store.Principal) {
	deptName, teamName := "", ""
	if p.DepartmentID != "" {
		if err := s.d.Store.R.QueryRowContext(r.Context(), `SELECT name FROM departments WHERE id = ?`, p.DepartmentID).Scan(&deptName); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if p.TeamID != "" {
		if err := s.d.Store.R.QueryRowContext(r.Context(), `SELECT name FROM teams WHERE id = ?`, p.TeamID).Scan(&teamName); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": p.ID, "name": p.Name, "role": p.Role,
		"department_id": p.DepartmentID, "department_name": deptName, "team_id": p.TeamID, "team_name": teamName,
		"ai_user": isAIUser(p), "ai_suspended": p.AISuspended, "timezone": s.location().String(),
		"capabilities": capabilities(p),
	})
}

func (s *Server) listModels(w http.ResponseWriter, _ *http.Request, _ store.Principal) {
	type modelView struct {
		ID                    string          `json:"id"`
		Tier                  string          `json:"tier"`
		InputMicroUSDPerMTok  int64           `json:"input_micro_usd_per_mtok"`
		OutputMicroUSDPerMTok int64           `json:"output_micro_usd_per_mtok"`
		ContextWindow         int             `json:"context_window"`
		MaxOutputTokens       int             `json:"max_output_tokens"`
		Supports              map[string]bool `json:"supports"`
	}
	var out []modelView
	for _, m := range s.d.Registry.Models() {
		out = append(out, modelView{ID: m.ID, Tier: string(m.Tier), InputMicroUSDPerMTok: m.Price.InputMicroUSDPerMTok,
			OutputMicroUSDPerMTok: m.Price.OutputMicroUSDPerMTok, ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens,
			Supports: map[string]bool{"stream": m.Supports.Stream, "tools": m.Supports.Tools, "vision": m.Supports.Vision, "json": m.Supports.JSON}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// requireAIUser 检查个人页面的前提：属于某个部门（路由层已排除企业管理层）。
func (s *Server) requireAIUser(w http.ResponseWriter, r *http.Request, p store.Principal) bool {
	if !isAIUser(p) {
		s.fail(w, r, errNotAIUser)
		return false
	}
	return true
}

// myQuota 返回今天的额度（R2、R8）：上限 = 基础额度 + 覆盖今天的提额，已用、冻结、剩余与刷新时刻。
func (s *Server) myQuota(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !s.requireAIUser(w, r, p) {
		return
	}
	st, err := s.d.Ledger.TodayQuota(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"quota": st, "timezone": s.location().String(), "suspended": p.AISuspended})
}

// parseDays 解析 days 参数：默认 14，范围 [1, 31]（R17）。
func parseDays(r *http.Request) (int, error) {
	v := r.URL.Query().Get("days")
	if v == "" {
		return 14, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 31 {
		return 0, errf(http.StatusBadRequest, "invalid_request", "days must be an integer between 1 and 31")
	}
	return n, nil
}

// dayRange 返回以今天结尾、共 days 天的日期范围（企业时区）。
func (s *Server) dayRange(days int) (string, string, error) {
	to := s.d.Ledger.Today()
	from, err := s.d.Ledger.AddDays(to, -(days - 1))
	return from, to, err
}

// myUsage 返回最近 N 天每天的额度与用量（R2）。
func (s *Server) myUsage(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !s.requireAIUser(w, r, p) {
		return
	}
	days, err := parseDays(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	from, to, err := s.dayRange(days)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items, err := s.d.Ledger.DailyUsage(r.Context(), p.ID, from, to)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "timezone": s.location().String(), "items": items})
}

// keyView 是“我的 AI”与 Key 分配页面上的一个 Key（不含明文与哈希）。
type keyView struct {
	ID                string         `json:"id"`
	Kind              string         `json:"kind"`
	PrincipalID       string         `json:"principal_id"`
	DepartmentID      string         `json:"department_id"`
	Models            []string       `json:"models"`
	BudgetPolicy      string         `json:"budget_policy"`
	Status            string         `json:"status"`
	EffectiveStatus   string         `json:"effective_status"`
	KeyPrefix         *string        `json:"key_prefix"`
	ExpiresAt         string         `json:"expires_at"`
	CreatedAt         string         `json:"created_at"`
	ApprovalRequestID *string        `json:"approval_request_id,omitempty"`
	ApplicationID     *string        `json:"application_id,omitempty"`
	RotatedFrom       *string        `json:"rotated_from,omitempty"`
	RevokedAt         *string        `json:"revoked_at,omitempty"`
	RevokeReason      *string        `json:"revoke_reason,omitempty"`
	Reveals           *revealHistory `json:"reveals,omitempty"`
}

type revealHistory struct {
	LastRevealedAt *string `json:"last_revealed_at"`
	Count7d        int     `json:"count_7d"`
}

const keySelect = `SELECT id, kind, principal_id, coalesce(department_id, ''), models_json, budget_policy, status, key_prefix, expires_at, created_at,
	approval_request_id, application_id, rotated_from, revoked_at, revoke_reason FROM grants`

func (s *Server) scanKey(row rowScanner) (keyView, error) {
	var v keyView
	var models string
	var prefix, approvalID, appID, rotated, reason sql.NullString
	var expires, created int64
	var revoked sql.NullInt64
	if err := row.Scan(&v.ID, &v.Kind, &v.PrincipalID, &v.DepartmentID, &models, &v.BudgetPolicy, &v.Status, &prefix, &expires, &created,
		&approvalID, &appID, &rotated, &revoked, &reason); err != nil {
		return v, err
	}
	if err := json.Unmarshal([]byte(models), &v.Models); err != nil {
		return v, err
	}
	v.KeyPrefix, v.ApprovalRequestID, v.ApplicationID, v.RotatedFrom, v.RevokeReason = nstr(prefix), nstr(approvalID), nstr(appID), nstr(rotated), nstr(reason)
	v.ExpiresAt, v.CreatedAt = ts(expires), ts(created)
	if revoked.Valid {
		v.RevokedAt = tsPtr(&revoked.Int64)
	}
	v.EffectiveStatus = v.Status
	if v.Status == "active" && !s.d.Now().Before(store.FromMillis(expires)) {
		v.EffectiveStatus = "expired"
	}
	return v, nil
}

// myKeys 列出自己的 Key（有效与签发中的在前，再按时间倒序，最多 50 个），附每个 Key 最近的查看记录（KTD6）：
// 登录令牌泄漏等于 Key 泄漏，所有者可以据此发现异常查看并找 AI 管理员撤销。
func (s *Server) myKeys(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !s.requireAIUser(w, r, p) {
		return
	}
	rows, err := s.d.Store.R.QueryContext(r.Context(), keySelect+` WHERE principal_id = ? AND kind <> 'byok'
		ORDER BY CASE WHEN status IN ('active', 'issuing') THEN 0 ELSE 1 END, created_at DESC, id DESC LIMIT 50`, p.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rows.Close()
	items := []keyView{}
	var ids []string
	for rows.Next() {
		v, err := s.scanKey(rows)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		items = append(items, v)
		ids = append(ids, v.ID)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, r, err)
		return
	}
	hist, err := s.d.Robot.RevealHistories(r.Context(), ids)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for i := range items {
		h := hist[items[i].ID]
		rh := &revealHistory{Count7d: h.Count7d}
		if h.LastRevealedAt != nil {
			v := h.LastRevealedAt.UTC().Format(time.RFC3339Nano)
			rh.LastRevealedAt = &v
		}
		items[i].Reveals = rh
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "suspended": p.AISuspended})
}
