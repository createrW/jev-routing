package controlplane

import (
	"database/sql"
	"net/http"
	"time"

	"jevrouting/internal/store"
)

// costRow 是一个部门在期间内的成本汇总（单位 micro-USD）。
type costRow struct {
	DepartmentID         string `json:"department_id"`
	DepartmentName       string `json:"department_name"`
	SettledMicros        int64  `json:"settled_micros"`
	ProvisionalMicros    int64  `json:"provisional_micros"`
	AdjustedMicros       int64  `json:"adjusted_micros"`
	TotalMicros          int64  `json:"total_micros"`
	ExcessMicros         int64  `json:"excess_micros"`
	InFlightHeldMicros   int64  `json:"in_flight_held_micros"`
	RequestsAdmitted     int64  `json:"requests_admitted"`
	RequestsInFlight     int64  `json:"requests_in_flight"`
	RequestsUsageUnknown int64  `json:"requests_usage_unknown"`
	RequestsRejected     int64  `json:"requests_rejected"`
	RoutingCostMicros    int64  `json:"routing_cost_micros"`
}

func (c *costRow) add(o costRow) {
	c.SettledMicros += o.SettledMicros
	c.ProvisionalMicros += o.ProvisionalMicros
	c.AdjustedMicros += o.AdjustedMicros
	c.TotalMicros += o.TotalMicros
	c.ExcessMicros += o.ExcessMicros
	c.InFlightHeldMicros += o.InFlightHeldMicros
	c.RequestsAdmitted += o.RequestsAdmitted
	c.RequestsInFlight += o.RequestsInFlight
	c.RequestsUsageUnknown += o.RequestsUsageUnknown
	c.RequestsRejected += o.RequestsRejected
	c.RoutingCostMicros += o.RoutingCostMicros
}

// costPeriod 解析 from/to（RFC3339）；默认是当前 UTC 自然月。
func (s *Server) costPeriod(r *http.Request) (time.Time, time.Time, error) {
	now := s.d.Now().UTC()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	q := r.URL.Query()
	var err error
	if v := q.Get("from"); v != "" {
		if from, err = parseTime("from", v); err != nil {
			return from, to, err
		}
	}
	if v := q.Get("to"); v != "" {
		if to, err = parseTime("to", v); err != nil {
			return from, to, err
		}
	}
	if !from.Before(to) {
		return from, to, errf(http.StatusBadRequest, "invalid_request", "from must be earlier than to")
	}
	return from, to, nil
}

// departmentCosts 从账本分录求和：按请求的准入时间（reservations.created_at，UTC）归属期间，部门取准入时的快照；
// 只统计 grant 账户上的分录，避免部门账户的镜像分录重复计数。在途冻结单列且不计入合计；
// Jev 路由费用（routing_cost）由平台承担，单列且不计入部门合计。
func (s *Server) departmentCosts(w http.ResponseWriter, r *http.Request, p store.Principal) {
	from, to, err := s.costPeriod(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ctx := r.Context()
	fromMs, toMs := store.Millis(from), store.Millis(to)
	rows := map[string]*costRow{}
	var order []string
	get := func(id string) *costRow {
		if c, ok := rows[id]; ok {
			return c
		}
		c := &costRow{DepartmentID: id}
		rows[id] = c
		order = append(order, id)
		return c
	}
	err = s.d.Store.ReadTx(ctx, func(tx *sql.Tx) error {
		depts, err := tx.QueryContext(ctx, `SELECT id, name FROM departments ORDER BY id`)
		if err != nil {
			return err
		}
		for depts.Next() {
			var id, name string
			if err := depts.Scan(&id, &name); err != nil {
				depts.Close()
				return err
			}
			get(id).DepartmentName = name
		}
		if err := depts.Err(); err != nil {
			depts.Close()
			return err
		}
		depts.Close()
		ledgerRows, err := tx.QueryContext(ctx, `SELECT r.department_id,
			coalesce(sum(CASE WHEN e.kind = 'settle' THEN e.settled_delta_micros END), 0),
			coalesce(sum(CASE WHEN e.kind = 'provisional' THEN e.settled_delta_micros END), 0),
			coalesce(sum(CASE WHEN e.kind = 'adjust' THEN e.settled_delta_micros END), 0),
			coalesce(sum(CASE WHEN e.kind IN ('overrun', 'adjust') THEN e.excess_delta_micros END), 0),
			coalesce(sum(e.held_delta_micros), 0)
			FROM ledger_entries e JOIN reservations r ON r.id = e.reservation_id
			WHERE e.account_id = 'grant:' || r.grant_id AND r.created_at >= ? AND r.created_at < ?
			GROUP BY r.department_id`, fromMs, toMs)
		if err != nil {
			return err
		}
		for ledgerRows.Next() {
			var id string
			var c costRow
			if err := ledgerRows.Scan(&id, &c.SettledMicros, &c.ProvisionalMicros, &c.AdjustedMicros, &c.ExcessMicros, &c.InFlightHeldMicros); err != nil {
				ledgerRows.Close()
				return err
			}
			row := get(id)
			row.SettledMicros, row.ProvisionalMicros, row.AdjustedMicros = c.SettledMicros, c.ProvisionalMicros, c.AdjustedMicros
			row.ExcessMicros, row.InFlightHeldMicros = c.ExcessMicros, c.InFlightHeldMicros
			row.TotalMicros = c.SettledMicros + c.ProvisionalMicros + c.AdjustedMicros
		}
		if err := ledgerRows.Err(); err != nil {
			ledgerRows.Close()
			return err
		}
		ledgerRows.Close()
		resRows, err := tx.QueryContext(ctx, `SELECT department_id, count(*), coalesce(sum(state = 'held'), 0), coalesce(sum(state = 'usage_unknown'), 0)
			FROM reservations WHERE created_at >= ? AND created_at < ? GROUP BY department_id`, fromMs, toMs)
		if err != nil {
			return err
		}
		for resRows.Next() {
			var id string
			var admitted, held, unknown int64
			if err := resRows.Scan(&id, &admitted, &held, &unknown); err != nil {
				resRows.Close()
				return err
			}
			row := get(id)
			row.RequestsAdmitted, row.RequestsInFlight, row.RequestsUsageUnknown = admitted, held, unknown
		}
		if err := resRows.Err(); err != nil {
			resRows.Close()
			return err
		}
		resRows.Close()
		traceRows, err := tx.QueryContext(ctx, `SELECT department_id, coalesce(sum(decision = 'rejected'), 0), coalesce(sum(routing_cost_micros), 0)
			FROM request_traces WHERE department_id IS NOT NULL AND received_at >= ? AND received_at < ? GROUP BY department_id`, fromMs, toMs)
		if err != nil {
			return err
		}
		defer traceRows.Close()
		for traceRows.Next() {
			var id string
			var rejected, routing int64
			if err := traceRows.Scan(&id, &rejected, &routing); err != nil {
				return err
			}
			row := get(id)
			row.RequestsRejected, row.RoutingCostMicros = rejected, routing
		}
		return traceRows.Err()
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := make([]costRow, 0, len(order))
	totals := costRow{DepartmentID: "*", DepartmentName: "合计"}
	notes := []string{
		"total_micros = settled + provisional + adjusted；excess_micros 是 settled 中超出预留的部分（已包含在 settled 中）",
		"in_flight_held_micros 是在途冻结（含 usage_unknown 的冻结），不计入 total_micros",
		"routing_cost_micros 是平台承担的 Jev 路由费用，不计入部门 total_micros",
		"期间按请求准入时间（UTC）归属，部门取准入时的快照",
	}
	if reqLang(r) == "en" {
		totals.DepartmentName = "Total"
		notes = []string{
			"total_micros = settled + provisional + adjusted; excess_micros is the subset of settled that exceeded admission holds",
			"in_flight_held_micros covers active admission holds (including usage_unknown) and is excluded from total_micros",
			"routing_cost_micros is platform-funded Jev classifier spend and is excluded from department totals",
			"Monthly reporting periods slice by UTC admission timestamp using the department snapshot captured at admission",
		}
	}
	for _, id := range order {
		items = append(items, *rows[id])
		totals.add(*rows[id])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"period":      map[string]string{"from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339)},
		"departments": items,
		"totals":      totals,
		"notes":       notes,
	})
}
