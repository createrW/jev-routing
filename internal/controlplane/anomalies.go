package controlplane

import (
	"database/sql"
	"net/http"
	"time"

	"jevrouting/internal/explain"
	"jevrouting/internal/store"
)

// anomalyScanLimit 是一次统计最多扫描的候选请求数；超出时响应里 truncated=true（不静默截断）。
const anomalyScanLimit = 20000

type anomalyView struct {
	JevRequestID    string              `json:"jev_request_id"`
	ReceivedAt      string              `json:"received_at"`
	PrincipalID     *string             `json:"principal_id"`
	TeamID          *string             `json:"team_id"`
	DepartmentID    *string             `json:"department_id"`
	RequestedModel  *string             `json:"requested_model"`
	TargetModel     *string             `json:"target_model"`
	ServedModel     *string             `json:"served_model"`
	Decision        string              `json:"decision"`
	RejectCode      *string             `json:"reject_code"`
	SettlementState *string             `json:"settlement_state"`
	Explanation     explain.Explanation `json:"explanation"`
}

// anomalies 是企业 AI 管理员的请求异常看板（R19）：近 N 天（默认 7，最多 31）按类别计数，并列出最近的异常请求，
// 每条附白话解释。用量未知的请求在对账页处理。
func (s *Server) anomalies(w http.ResponseWriter, r *http.Request, _ store.Principal) {
	days := 7
	if r.URL.Query().Get("days") != "" {
		n, err := parseDays(r)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		days = n
	}
	since := s.d.Now().Add(-time.Duration(days) * 24 * time.Hour)
	rows, err := s.d.Store.R.QueryContext(r.Context(), `SELECT jev_request_id, received_at, principal_id, team_id, department_id, requested_model,
		target_model, served_model, decision, reject_code, settlement_state, coalesce(attempts_count, 0), coalesce(route_source, ''), coalesce(cost_micros, 0)
		FROM request_traces WHERE received_at >= ? AND (decision = 'rejected' OR attempts_count > 1
			OR settlement_state IN ('usage_unknown', 'provisional') OR route_source = 'static_fallback'
			OR (served_model IS NULL AND settlement_state IS NOT NULL AND settlement_state <> 'held'))
		ORDER BY received_at DESC, jev_request_id DESC LIMIT ?`, store.Millis(since), anomalyScanLimit+1)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rows.Close()
	counts := map[string]int{}
	for _, c := range explain.Categories {
		counts[c] = 0
	}
	recent := []anomalyView{}
	scanned, truncated := 0, false
	for rows.Next() {
		if scanned == anomalyScanLimit {
			truncated = true
			break
		}
		scanned++
		var v anomalyView
		var received, attempts, cost int64
		var principal, team, dept, reqModel, target, served, rejCode, settle sql.NullString
		var routeSource string
		if err := rows.Scan(&v.JevRequestID, &received, &principal, &team, &dept, &reqModel, &target, &served, &v.Decision, &rejCode, &settle,
			&attempts, &routeSource, &cost); err != nil {
			s.fail(w, r, err)
			return
		}
		v.ReceivedAt = ts(received)
		v.PrincipalID, v.TeamID, v.DepartmentID, v.RequestedModel = nstr(principal), nstr(team), nstr(dept), nstr(reqModel)
		v.TargetModel, v.ServedModel, v.RejectCode, v.SettlementState = nstr(target), nstr(served), nstr(rejCode), nstr(settle)
		v.Explanation = explain.RequestLang(explain.Facts{Decision: v.Decision, RejectCode: rejCode.String, TargetModel: target.String,
			ServedModel: served.String, AttemptsCount: attempts, SettlementState: settle.String, RouteSource: routeSource, CostMicros: cost,
			ResetAt: s.resetAfter(received), Location: s.location()}, reqLang(r))
		if !v.Explanation.Anomalous() {
			continue
		}
		counts[v.Explanation.Category]++
		if len(recent) < 50 {
			recent = append(recent, v)
		}
	}
	if err := rows.Err(); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "since": since.UTC().Format(time.RFC3339), "counts": counts,
		"titles": explain.CategoryTitlesFor(reqLang(r)), "order": explain.Categories, "recent": recent, "truncated": truncated})
}

// resetAfter 返回某个时刻之后的第一个企业时区 0 点（当日额度的刷新时刻）。
func (s *Server) resetAfter(ms int64) time.Time {
	reset, err := s.d.Ledger.ResetAt(s.d.Ledger.QuotaDay(store.FromMillis(ms)))
	if err != nil {
		return time.Time{}
	}
	return reset
}
