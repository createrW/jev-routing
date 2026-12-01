package controlplane

import (
	"errors"
	"net/http"
	"strings"

	"jevrouting/internal/byok"
	"jevrouting/internal/store"
)

func (s *Server) listConnections(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if s.d.Byok == nil {
		s.fail(w, r, errf(http.StatusServiceUnavailable, "byok_unavailable", "BYOK service is not configured"))
		return
	}
	items, err := s.d.Byok.ListConnections(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) createConnection(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if s.d.Byok == nil {
		s.fail(w, r, errf(http.StatusServiceUnavailable, "byok_unavailable", "BYOK service is not configured"))
		return
	}
	var in byok.CreateInput
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	view, err := s.d.Byok.CreateConnection(r.Context(), p.ID, in)
	if err != nil {
		s.fail(w, r, mapByokErr(err))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"connection": view})
}

func (s *Server) updateConnection(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if s.d.Byok == nil {
		s.fail(w, r, errf(http.StatusServiceUnavailable, "byok_unavailable", "BYOK service is not configured"))
		return
	}
	var in byok.UpdateInput
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	id := r.PathValue("id")
	view, err := s.d.Byok.UpdateConnection(r.Context(), p.ID, id, in)
	if err != nil {
		s.fail(w, r, mapByokErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": view})
}

func (s *Server) enableConnection(w http.ResponseWriter, r *http.Request, p store.Principal) {
	s.setConnectionStatus(w, r, p, byok.StatusActive)
}

func (s *Server) disableConnection(w http.ResponseWriter, r *http.Request, p store.Principal) {
	s.setConnectionStatus(w, r, p, byok.StatusDisabled)
}

func (s *Server) setConnectionStatus(w http.ResponseWriter, r *http.Request, p store.Principal, status string) {
	if s.d.Byok == nil {
		s.fail(w, r, errf(http.StatusServiceUnavailable, "byok_unavailable", "BYOK service is not configured"))
		return
	}
	id := r.PathValue("id")
	view, err := s.d.Byok.SetConnectionStatus(r.Context(), p.ID, id, status)
	if err != nil {
		s.fail(w, r, mapByokErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": view})
}

type byokUsageRow struct {
	ConnectionID        string `json:"connection_id"`
	ConnectionName      string `json:"connection_name"`
	ConnectionKind      string `json:"connection_kind"`
	Model               string `json:"model"`
	Requests            int64  `json:"requests"`
	PromptTokens        int64  `json:"prompt_tokens"`
	CompletionTokens    int64  `json:"completion_tokens"`
	KnownCostMicros     int64  `json:"known_cost_micros"`
	UnknownCostRequests int64  `json:"unknown_cost_requests"`
}

// myByokUsage 返回当前登录人本人按连接与模型聚合的 BYOK 用量（含未知成本请求计数）。
func (s *Server) myByokUsage(w http.ResponseWriter, r *http.Request, p store.Principal) {
	ctx := r.Context()
	rows, err := s.d.Store.R.QueryContext(ctx, `
		SELECT
			a.connection_id,
			COALESCE(uc.name, ''),
			COALESCE(uc.kind, ''),
			a.model,
			COUNT(DISTINCT a.reservation_id) AS requests,
			COALESCE(SUM(COALESCE(a.prompt_tokens, 0)), 0) AS prompt_tokens,
			COALESCE(SUM(COALESCE(a.completion_tokens, 0)), 0) AS completion_tokens,
			COALESCE(SUM(CASE WHEN a.pricing_known = 1 AND a.cost_micros IS NOT NULL THEN a.cost_micros ELSE 0 END), 0) AS known_cost_micros,
			COUNT(DISTINCT CASE WHEN (a.pricing_known = 0 AND a.usage_state = 'reported') OR a.usage_state = 'ambiguous' THEN a.reservation_id END) AS unknown_cost_requests
		FROM attempts a
		JOIN reservations r ON r.id = a.reservation_id
		LEFT JOIN user_connections uc ON uc.id = a.connection_id
		WHERE r.principal_id = ? AND a.connection_id IS NOT NULL
		GROUP BY a.connection_id, uc.name, uc.kind, a.model
		ORDER BY requests DESC, a.connection_id ASC, a.model ASC`, p.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rows.Close()

	items := []byokUsageRow{}
	for rows.Next() {
		var row byokUsageRow
		var rawModel string
		if err := rows.Scan(&row.ConnectionID, &row.ConnectionName, &row.ConnectionKind, &rawModel,
			&row.Requests, &row.PromptTokens, &row.CompletionTokens, &row.KnownCostMicros, &row.UnknownCostRequests); err != nil {
			s.fail(w, r, err)
			return
		}
		row.Model = strings.TrimPrefix(rawModel, row.ConnectionID+"/")
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, r, err)
		return
	}

	var totalReq, totalPrompt, totalComp, totalKnownCost, totalUnknownReq int64
	if err := s.d.Store.R.QueryRowContext(ctx, `
		SELECT
			COUNT(DISTINCT a.reservation_id),
			COALESCE(SUM(COALESCE(a.prompt_tokens, 0)), 0),
			COALESCE(SUM(COALESCE(a.completion_tokens, 0)), 0),
			COALESCE(SUM(CASE WHEN a.pricing_known = 1 AND a.cost_micros IS NOT NULL THEN a.cost_micros ELSE 0 END), 0),
			COUNT(DISTINCT CASE WHEN (a.pricing_known = 0 AND a.usage_state = 'reported') OR a.usage_state = 'ambiguous' THEN a.reservation_id END)
		FROM attempts a
		JOIN reservations r ON r.id = a.reservation_id
		WHERE r.principal_id = ? AND a.connection_id IS NOT NULL`, p.ID).
		Scan(&totalReq, &totalPrompt, &totalComp, &totalKnownCost, &totalUnknownReq); err != nil {
		s.fail(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"principal_id": p.ID,
		"summary": map[string]int64{
			"requests":              totalReq,
			"prompt_tokens":         totalPrompt,
			"completion_tokens":     totalComp,
			"known_cost_micros":     totalKnownCost,
			"unknown_cost_requests": totalUnknownReq,
		},
		"items": items,
	})
}

func mapByokErr(err error) error {
	var ve *byok.ValidationError
	if errors.As(err, &ve) {
		return errf(ve.Status, ve.Code, "%s", ve.Message)
	}
	return err
}
