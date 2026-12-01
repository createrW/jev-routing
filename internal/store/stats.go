package store

import (
	"context"
	"database/sql"
	"os"
	"sort"
	"time"
)

// DBStats 是数据库的只读统计（开发者看板，计划 003 的 KTD11）。路径由调用方决定如何展示（看板只显示相对路径）。
type DBStats struct {
	Path          string           `json:"-"`
	FileBytes     int64            `json:"file_bytes"`
	WALBytes      int64            `json:"wal_bytes"`
	JournalMode   string           `json:"journal_mode"`
	PageSize      int64            `json:"page_size"`
	PageCount     int64            `json:"page_count"`
	FreelistCount int64            `json:"freelist_count"`
	SchemaVersion int              `json:"schema_version"`
	Rows          map[string]int64 `json:"rows"`
	// OpenReconciliation 是待处理的对账项数。
	OpenReconciliation int64 `json:"open_reconciliation_items"`
}

// statTables 是看板展示行数的主要表。
var statTables = []string{"principals", "teams", "grants", "user_connections", "budget_accounts", "reservations", "attempts", "ledger_entries", "request_traces",
	"approval_requests", "quota_overrides", "outbox", "reconciliation_items", "audit_log", "support_threads", "support_messages", "support_escalations"}

// Stats 读取数据库文件大小、日志模式、页数、迁移版本与主要表的行数（只读）。
func (s *Store) Stats(ctx context.Context) (DBStats, error) {
	st := DBStats{Path: s.Path, Rows: map[string]int64{}}
	if fi, err := os.Stat(s.Path); err == nil {
		st.FileBytes = fi.Size()
	}
	if fi, err := os.Stat(s.Path + "-wal"); err == nil {
		st.WALBytes = fi.Size()
	}
	err := s.ReadTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []struct {
			pragma string
			dst    any
		}{{"journal_mode", &st.JournalMode}, {"page_size", &st.PageSize}, {"page_count", &st.PageCount}, {"freelist_count", &st.FreelistCount}} {
			if err := tx.QueryRowContext(ctx, `PRAGMA `+q.pragma).Scan(q.dst); err != nil {
				return err
			}
		}
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(version), 0) FROM jev_schema_migrations`).Scan(&st.SchemaVersion); err != nil {
			return err
		}
		for _, table := range statTables {
			var n int64
			// 表名来自上面的常量列表，不是用户输入。
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
				return err
			}
			st.Rows[table] = n
		}
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM reconciliation_items WHERE status = 'open'`).Scan(&st.OpenReconciliation)
	})
	return st, err
}

// TrafficStats 是一段时间内请求追踪的汇总（开发者看板）。
type TrafficStats struct {
	WindowMinutes int              `json:"window_minutes"`
	Total         int64            `json:"total"`
	ByDecision    map[string]int64 `json:"by_decision"`
	ByRejectCode  map[string]int64 `json:"by_reject_code"`
	ByServedModel map[string]int64 `json:"by_served_model"`
	ByRouteSource map[string]int64 `json:"by_route_source"`
	LatencyP50MS  *int64           `json:"latency_p50_ms"`
	LatencyP95MS  *int64           `json:"latency_p95_ms"`
	// LatencySamples 是参与延迟统计的请求数；超过上限时只取最近的一部分，LatencyTruncated 为 true。
	LatencySamples   int  `json:"latency_samples"`
	LatencyTruncated bool `json:"latency_truncated"`
}

// maxLatencySamples 是计算延迟分位数时最多读取的请求数。
const maxLatencySamples = 50_000

// Traffic 汇总 since 之后收到的请求：按结果、拒绝码、实际模型、路由来源计数，以及已完成请求的网关延迟 p50 与 p95。
func (s *Store) Traffic(ctx context.Context, since time.Time, windowMinutes int) (TrafficStats, error) {
	out := TrafficStats{WindowMinutes: windowMinutes, ByDecision: map[string]int64{}, ByRejectCode: map[string]int64{},
		ByServedModel: map[string]int64{}, ByRouteSource: map[string]int64{}}
	from := Millis(since)
	err := s.ReadTx(ctx, func(tx *sql.Tx) error {
		groups := []struct {
			col string
			dst map[string]int64
		}{{"decision", out.ByDecision}, {"reject_code", out.ByRejectCode}, {"served_model", out.ByServedModel}, {"route_source", out.ByRouteSource}}
		for _, g := range groups {
			// 列名来自上面的常量列表。
			rows, err := tx.QueryContext(ctx, `SELECT coalesce(`+g.col+`, ''), count(*) FROM request_traces WHERE received_at >= ? GROUP BY 1`, from)
			if err != nil {
				return err
			}
			for rows.Next() {
				var k string
				var n int64
				if err := rows.Scan(&k, &n); err != nil {
					rows.Close()
					return err
				}
				if k == "" {
					if g.col == "decision" {
						k = "unknown"
					} else {
						continue
					}
				}
				g.dst[k] = n
				if g.col == "decision" {
					out.Total += n
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
		rows, err := tx.QueryContext(ctx, `SELECT latency_ms FROM request_traces WHERE received_at >= ? AND latency_ms IS NOT NULL
			ORDER BY received_at DESC LIMIT ?`, from, maxLatencySamples+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var lat []int64
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err != nil {
				return err
			}
			lat = append(lat, v)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(lat) > maxLatencySamples {
			lat, out.LatencyTruncated = lat[:maxLatencySamples], true
		}
		out.LatencySamples = len(lat)
		if len(lat) > 0 {
			sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
			p50, p95 := percentile(lat, 50), percentile(lat, 95)
			out.LatencyP50MS, out.LatencyP95MS = &p50, &p95
		}
		return nil
	})
	return out, err
}

// percentile 返回已排序样本的第 p 百分位（最近秩法）。
func percentile(sorted []int64, p int) int64 {
	idx := (len(sorted)*p + 99) / 100
	if idx < 1 {
		idx = 1
	}
	if idx > len(sorted) {
		idx = len(sorted)
	}
	return sorted[idx-1]
}
