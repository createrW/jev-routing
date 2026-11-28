package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestTrafficAndDatabaseStats(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := fixedNow
	insert := func(id string, ago time.Duration, decision, rejectCode, served, source string, latency any) {
		t.Helper()
		exec(t, s, `INSERT INTO request_traces (jev_request_id, received_at, endpoint, stream, decision, reject_code, served_model, route_source, latency_ms)
			VALUES (?, ?, '/v1/chat/completions', 0, ?, nullif(?, ''), nullif(?, ''), nullif(?, ''), ?)`, id, Millis(now.Add(-ago)), decision, rejectCode, served, source, latency)
	}
	for i := 1; i <= 20; i++ {
		insert(fmt.Sprintf("ok-%02d", i), time.Duration(i)*time.Minute, "admitted", "", "mockllm/cheap-mini", "jev", int64(i*10))
	}
	insert("rej-1", 5*time.Minute, "rejected", "daily_quota_exhausted", "", "", nil)
	insert("old-1", 3*time.Hour, "admitted", "", "mockllm/std-plus", "static_fallback", int64(5000))
	hour, err := s.Traffic(ctx, now.Add(-time.Hour), 60)
	if err != nil {
		t.Fatal(err)
	}
	if hour.Total != 21 || hour.ByDecision["admitted"] != 20 || hour.ByDecision["rejected"] != 1 || hour.ByRejectCode["daily_quota_exhausted"] != 1 ||
		hour.ByServedModel["mockllm/cheap-mini"] != 20 || hour.ByRouteSource["jev"] != 20 || hour.LatencySamples != 20 {
		t.Fatalf("last hour = %+v", hour)
	}
	if *hour.LatencyP50MS != 100 || *hour.LatencyP95MS != 190 {
		t.Fatalf("p50 %d p95 %d, want 100 / 190", *hour.LatencyP50MS, *hour.LatencyP95MS)
	}
	day, err := s.Traffic(ctx, now.Add(-24*time.Hour), 1440)
	if err != nil || day.Total != 22 || day.ByRouteSource["static_fallback"] != 1 || *day.LatencyP95MS != 200 {
		t.Fatalf("last day = %+v err %v", day, err)
	}
	empty, err := s.Traffic(ctx, now.Add(time.Hour), 60)
	if err != nil || empty.Total != 0 || empty.LatencyP50MS != nil {
		t.Fatalf("empty window = %+v err %v", empty, err)
	}
	st, err := s.Stats(ctx)
	if err != nil || st.SchemaVersion != 5 || st.JournalMode != "wal" || st.Rows["request_traces"] != 22 || st.FileBytes <= 0 || st.PageCount <= 0 {
		t.Fatalf("db stats = %+v err %v", st, err)
	}
}
