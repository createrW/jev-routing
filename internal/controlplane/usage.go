package controlplane

import (
	"net/http"

	"jevrouting/internal/ledger"
	"jevrouting/internal/store"
)

// teamUsage 是管理层的用量看板（R17、AE10）：团队负责人看本团队，部门负责人看本部门各团队，企业管理层看全部团队
// （可以用 department_id 或 team_id 缩小）。按天给出每个团队的合计与团队内每个人的用量，默认最近 14 天，最多 31 天。
func (s *Server) teamUsage(w http.ResponseWriter, r *http.Request, p store.Principal) {
	days, err := parseDays(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := r.URL.Query()
	var scope ledger.UsageScope
	switch p.Role {
	case roleTeamLead:
		if p.TeamID == "" {
			s.fail(w, r, errNoScope)
			return
		}
		scope.TeamID = p.TeamID
	case roleDeptHead:
		if p.DepartmentID == "" {
			s.fail(w, r, errNoScope)
			return
		}
		scope.DepartmentID = p.DepartmentID
		if t := q.Get("team_id"); t != "" {
			var dept string
			if err := s.d.Store.R.QueryRowContext(r.Context(), `SELECT department_id FROM teams WHERE id = ?`, t).Scan(&dept); err != nil || dept != p.DepartmentID {
				s.fail(w, r, errNotFound)
				return
			}
			scope = ledger.UsageScope{TeamID: t}
		}
	default: // 企业管理层
		scope.All = true
		if d := q.Get("department_id"); d != "" {
			scope = ledger.UsageScope{DepartmentID: d}
		}
		if t := q.Get("team_id"); t != "" {
			scope = ledger.UsageScope{TeamID: t}
		}
	}
	from, to, err := s.dayRange(days)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	teams, err := s.d.Ledger.TeamUsageByDay(r.Context(), scope, from, to)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if teams == nil {
		teams = []ledger.TeamUsage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "timezone": s.location().String(), "teams": teams})
}
