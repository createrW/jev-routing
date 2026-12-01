package controlplane

import (
	"database/sql"
	"errors"
	"net/http"

	"jevrouting/internal/store"
)

// cancelInFlightRequest 主动取消本人名下仍在途的 BYOK 请求；跨用户或不存在一律返回 404。
func (s *Server) cancelInFlightRequest(w http.ResponseWriter, r *http.Request, p store.Principal) {
	id := r.PathValue("id")
	var tracePrincipal sql.NullString
	var settleState sql.NullString
	err := s.d.Store.R.QueryRowContext(r.Context(),
		`SELECT principal_id, settlement_state FROM request_traces WHERE jev_request_id = ?`, id).
		Scan(&tracePrincipal, &settleState)
	if errors.Is(err, sql.ErrNoRows) {
		s.fail(w, r, store.ErrNotFound)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !tracePrincipal.Valid || tracePrincipal.String != p.ID {
		s.fail(w, r, store.ErrNotFound)
		return
	}
	cancelled := false
	if s.d.Canceller != nil {
		cancelled = s.d.Canceller.Cancel(id, p.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jev_request_id":   id,
		"cancelled":        cancelled,
		"settlement_state": nstr(settleState),
	})
}
