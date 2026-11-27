package bifrostboot_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/mockllm"
	"jevrouting/internal/testutil"
)

const markerHeader = "X-Probe-Marker"

// logRow 是 /api/logs 返回的日志行中探针关心的字段。
type logRow struct {
	ID                string         `json:"id"`
	ParentRequestID   *string        `json:"parent_request_id"`
	FallbackIndex     int            `json:"fallback_index"`
	Provider          string         `json:"provider"`
	Model             string         `json:"model"`
	Status            string         `json:"status"`
	Cost              *float64       `json:"cost"`
	Stream            bool           `json:"stream"`
	VirtualKeyID      string         `json:"virtual_key_id"`
	Metadata          map[string]any `json:"metadata"`
	RoutingEngineLogs string         `json:"routing_engine_logs"`
	TokenUsage        *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"token_usage"`
}

func queryLogs(st *testutil.Stack, q url.Values) ([]logRow, []byte) {
	var raw json.RawMessage
	st.Admin(http.MethodGet, "/api/logs?"+q.Encode(), nil, &raw)
	var out struct {
		Logs []logRow `json:"logs"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.Logs, raw
}

// waitLog 等待某个 id 的日志行写入且不再是 processing（日志约每 5 秒异步落盘一批）。
func waitLog(t *testing.T, st *testutil.Stack, id string) (logRow, []byte) {
	t.Helper()
	var row logRow
	var raw []byte
	testutil.Eventually(t, 30*time.Second, "log row "+id, func() bool {
		rows, body := queryLogs(st, url.Values{"request_id": {id}})
		for _, r := range rows {
			if r.ID == id && r.Status != "processing" {
				row, raw = r, body
				return true
			}
		}
		return false
	})
	return row, raw
}

func rewriteFromBody(_ string, body []byte) []byte {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	rw, ok := m["probe_rewrite"].(map[string]any)
	if !ok {
		return nil
	}
	delete(m, "probe_rewrite")
	for k, v := range rw {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func hookNames(evs []testutil.ProbeEvent) []string {
	var out []string
	for _, e := range evs {
		s := e.Hook
		if e.Hook == "pre_llm" || e.Hook == "post_llm" {
			s += "#" + strconv.Itoa(e.FallbackIndex)
		}
		out = append(out, s)
	}
	return out
}

func find(evs []testutil.ProbeEvent, hook string) []testutil.ProbeEvent {
	var out []testutil.ProbeEvent
	for _, e := range evs {
		if e.Hook == hook {
			out = append(out, e)
		}
	}
	return out
}

func TestHookProbe(t *testing.T) {
	probe := &testutil.ProbePlugin{
		EchoMarkerHeader:  markerHeader,
		RewriteBody:       rewriteFromBody,
		OverrideRequestID: func(m string) string { return "probe-" + m },
		LLMExtraHeaders: func(m string) map[string][]string {
			return map[string][]string{mockllm.CorrelationHeader: {"probe-" + m}}
		},
		LLMDimensions:   func(m string) map[string]string { return map[string]string{"jev_request_id": "probe-" + m} },
		RoutingLog:      func(m string) string { return "probe decision for " + m },
		RoutingLogPre:   func(m string) string { return "probe gate for " + m },
		ResponseHeaders: map[string]string{"X-Jev-Probe": "1"},
		ShortCircuitPre: func(req *schemas.HTTPRequest) *schemas.HTTPResponse {
			if req.CaseInsensitiveHeaderLookup("x-probe-precut") == "1" {
				return &schemas.HTTPResponse{StatusCode: 418, Headers: map[string]string{"Content-Type": "application/json"},
					Body: []byte(`{"error":{"code":"probe_precut"}}`)}
			}
			return nil
		},
		ShortCircuitLLM: func(provider, model string, fb int) *schemas.BifrostError {
			if model != "strong-pro" {
				return nil
			}
			st := 403
			return &schemas.BifrostError{StatusCode: &st, Type: schemas.Ptr("route_not_approved"), AllowFallbacks: schemas.Ptr(false),
				Error: &schemas.ErrorField{Type: schemas.Ptr("route_not_approved"), Code: schemas.Ptr("route_not_approved"), Message: "probe guard"}}
		},
	}
	blocker := &testutil.ProbePlugin{
		PluginName: "jev-probe-blocker",
		MarkerKey:  "jev-probe-blocker-marker",
		ShortCircuitPre: func(req *schemas.HTTPRequest) *schemas.HTTPResponse {
			if req.CaseInsensitiveHeaderLookup("x-probe-block") == "1" {
				return &schemas.HTTPResponse{StatusCode: 451, Headers: map[string]string{"Content-Type": "application/json"},
					Body: []byte(`{"error":{"code":"probe_blocked"}}`)}
			}
			return nil
		},
	}
	st := testutil.StartStack(t, testutil.StackOptions{Plugins: []bifrostboot.Plugin{
		{Plugin: probe, Placement: schemas.PluginPlacementPreBuiltin, Order: 0},
		{Plugin: blocker, Placement: schemas.PluginPlacementPostBuiltin, Order: 0},
	}})
	vk := st.CreateVK("probe", []string{"cheap-mini", "std-plus", "strong-pro"})
	auth := map[string]string{"Authorization": "Bearer " + vk.Value}
	with := func(extra map[string]string) map[string]string {
		h := map[string]string{}
		for k, v := range auth {
			h[k] = v
		}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	chat := func(body []byte, headers map[string]string) (*http.Response, []byte, string) {
		resp, data := st.Do(http.MethodPost, "/v1/chat/completions", body, headers)
		return resp, data, resp.Header.Get(markerHeader)
	}

	var markerA, markerB string

	t.Run("non_stream_success_rewrite_and_ctx_bridge", func(t *testing.T) {
		resp, body, m := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe A [[mock:tokens=40]]", false,
			map[string]any{"probe_rewrite": map[string]any{"model": "mockllm/std-plus", "max_tokens": 18}}), auth)
		markerA = m
		if resp.StatusCode != 200 || m == "" {
			t.Fatalf("status %d marker %q body %s", resp.StatusCode, m, body)
		}
		evs := probe.EventsFor(m)
		t.Logf("OBSERVED non-stream success: %v", hookNames(evs))
		recs := st.Mock.Requests("probe-" + m)
		if len(recs) != 1 || recs[0].Model != "std-plus" || recs[0].CompletionTokens != 18 {
			t.Fatalf("rewritten body did not reach mockllm (model std-plus, max_tokens 18): %+v", recs)
		}
		pre := find(evs, "pre_llm")
		post := find(evs, "post_llm")
		if len(pre) != 1 || len(post) != 1 || pre[0].Model != "std-plus" || pre[0].FallbackIndex != 0 {
			t.Fatalf("pre/post llm events = %+v / %+v", pre, post)
		}
		if pre[0].RequestID != "probe-"+m || post[0].RequestID != "probe-"+m {
			t.Errorf("request id override not visible in LLM hooks: pre=%q post=%q", pre[0].RequestID, post[0].RequestID)
		}
		t.Logf("OBSERVED routing engine log entries visible in PostLLMHook: %d", post[0].RoutingLogs)
		if !post[0].HasUsage || post[0].UsageComplete != 18 {
			t.Errorf("post_llm usage = %+v", post[0])
		}
		hp := find(evs, "http_post")
		if len(hp) != 1 || hp[0].Status != 200 {
			t.Fatalf("http_post = %+v", hp)
		}
		if hp[0].LLMMarker != "" {
			t.Errorf("value set in PreLLMHook unexpectedly visible in HTTPTransportPostHook: %q", hp[0].LLMMarker)
		}
		if resp.Header.Get("X-Jev-Probe") != "1" {
			t.Errorf("ResponseHeadersHook header missing on non-stream response")
		}
		order := hookNames(evs)
		if !slices.Equal(order, []string{"http_pre", "pre_request", "pre_llm#0", "post_llm#0", "http_post", "resp_headers"}) {
			t.Errorf("unexpected non-stream hook order %v", order)
		}
		t.Logf("OBSERVED response headers: x-request-id=%q x-bifrost-request-id=%q", resp.Header.Get("x-request-id"), resp.Header.Get("x-bifrost-request-id"))
	})

	t.Run("openai_min_output_tokens_clamp", func(t *testing.T) {
		// OpenAI 适配器把小于 16 的 max_completion_tokens 抬到 16（core providers/openai/chat.go:66）。
		_, body, m := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe A2 [[mock:tokens=40]]", false,
			map[string]any{"probe_rewrite": map[string]any{"max_tokens": 7}}), auth)
		recs := st.Mock.Requests("probe-" + m)
		if len(recs) != 1 || recs[0].CompletionTokens != 16 {
			t.Fatalf("expected provider to receive the clamped cap 16, got %+v (%s)", recs, body)
		}
		t.Logf("OBSERVED max_tokens=7 reaches the provider as 16 (completion=%d)", recs[0].CompletionTokens)
	})

	t.Run("non_stream_fallback_final_failure", func(t *testing.T) {
		resp, body, m := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe B [[mock:status=500]]", false,
			map[string]any{"probe_rewrite": map[string]any{"fallbacks": []string{"mockllm/std-plus"}}}), auth)
		markerB = m
		evs := probe.EventsFor(m)
		t.Logf("OBSERVED non-stream fallback failure (status %d): %v body=%s", resp.StatusCode, hookNames(evs), body)
		recs := st.Mock.Requests("probe-" + m)
		if len(recs) != 2 || recs[0].Model != "cheap-mini" || recs[1].Model != "std-plus" {
			t.Fatalf("expected primary + fallback at mockllm with the same correlation id, got %+v", recs)
		}
		pre := find(evs, "pre_llm")
		post := find(evs, "post_llm")
		if len(pre) != 2 || len(post) != 2 || pre[1].FallbackIndex != 1 || post[0].Status != 500 || post[1].Status != 500 {
			t.Fatalf("per-attempt hooks = pre %+v post %+v", pre, post)
		}
		if n := len(find(evs, "http_post")); n != 1 {
			t.Errorf("http_post ran %d times, want once per request", n)
		}
		if resp.StatusCode < 500 {
			t.Errorf("client status %d, want 5xx", resp.StatusCode)
		}
	})

	t.Run("stream_success", func(t *testing.T) {
		resp, body, m := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe C [[mock:tokens=3]]", true, nil), auth)
		evs := probe.EventsFor(m)
		t.Logf("OBSERVED stream success: %v", hookNames(evs))
		frames := testutil.SSEFrames(body)
		if resp.StatusCode != 200 || len(frames) == 0 || frames[len(frames)-1] != "[DONE]" {
			t.Fatalf("status %d frames %v", resp.StatusCode, frames)
		}
		if resp.Header.Get("X-Jev-Probe") != "1" {
			t.Errorf("ResponseHeadersHook could not set a streaming response header")
		}
		if recs := st.Mock.Requests("probe-" + m); len(recs) != 1 || !recs[0].IncludeUsage {
			t.Errorf("Bifrost should set stream_options.include_usage for streams even when the client omits it: %+v", recs)
		}
		post := find(evs, "post_llm")
		last := post[len(post)-1]
		if !last.StreamEnd || !last.HasUsage || last.UsageComplete != 3 {
			t.Errorf("final post_llm = %+v, want StreamEnd with usage completion=3", last)
		}
		for _, e := range post[:len(post)-1] {
			if e.StreamEnd {
				t.Errorf("non-final chunk marked as stream end: %+v", e)
			}
		}
		if n := len(find(evs, "http_post")); n != 1 {
			t.Errorf("http_post ran %d times for a stream, want 1", n)
		}
	})

	t.Run("stream_midstream_error_no_fallback_after_output", func(t *testing.T) {
		resp, body, m := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe D [[mock:midstream_error_after=2]]", true,
			map[string]any{"probe_rewrite": map[string]any{"fallbacks": []string{"mockllm/std-plus"}}}), auth)
		evs := probe.EventsFor(m)
		t.Logf("OBSERVED stream midstream error (status %d): %v last frames=%v", resp.StatusCode, hookNames(evs), tail(testutil.SSEFrames(body), 2))
		recs := st.Mock.Requests("probe-" + m)
		if len(recs) != 1 {
			t.Fatalf("fallback attempted after partial stream output (R17): %+v", recs)
		}
		post := find(evs, "post_llm")
		last := post[len(post)-1]
		if !last.StreamEnd || last.ErrMessage == "" {
			t.Errorf("final post_llm = %+v, want an error with StreamEnd", last)
		}
		t.Logf("OBSERVED midstream error evidence: status=%d type=%q billed=%v(%d/%d) estimated=%v", last.Status, last.ErrType, last.HasBilled, last.BilledPrompt, last.BilledComple, last.BilledEstim)
	})

	t.Run("stream_client_disconnect", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, st.BaseURL+"/v1/chat/completions",
			bytes.NewReader(testutil.ChatJSON("mockllm/cheap-mini", "probe E [[mock:hang]] [[mock:tokens=2]]", true, nil)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+vk.Value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		m := resp.Header.Get(markerHeader)
		br := bufio.NewReader(resp.Body)
		contents := 0
		for contents < 2 {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if strings.HasPrefix(line, "data:") && strings.Contains(line, `"content"`) && !strings.Contains(line, `"content":""`) {
				contents++
			}
		}
		cancel()
		resp.Body.Close()
		testutil.Eventually(t, 10*time.Second, "post_llm after disconnect", func() bool {
			for _, e := range find(probe.EventsFor(m), "post_llm") {
				if e.StreamEnd {
					return true
				}
			}
			return false
		})
		testutil.Eventually(t, 10*time.Second, "mock observes cancel", func() bool {
			recs := st.Mock.Requests("probe-" + m)
			return len(recs) == 1 && recs[0].CancelObserved
		})
		time.Sleep(300 * time.Millisecond) // 给 deferred teardown 中的 completer 留出时间
		evs := probe.EventsFor(m)
		post := find(evs, "post_llm")
		last := post[len(post)-1]
		t.Logf("OBSERVED client disconnect: %v", hookNames(evs))
		t.Logf("OBSERVED disconnect evidence: status=%d type=%q msg=%q billed=%v(%d/%d) estimated=%v http_post=%d",
			last.Status, last.ErrType, last.ErrMessage, last.HasBilled, last.BilledPrompt, last.BilledComple, last.BilledEstim, len(find(evs, "http_post")))
		if last.Status != 499 {
			t.Errorf("disconnect status = %d, want 499", last.Status)
		}
	})

	t.Run("later_plugin_short_circuits_pre_hook", func(t *testing.T) {
		resp, body, m := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe F", false, nil), with(map[string]string{"x-probe-block": "1"}))
		evs := probe.EventsFor(m)
		t.Logf("OBSERVED later plugin short-circuit (status %d): %v", resp.StatusCode, hookNames(evs))
		if resp.StatusCode != 451 || !strings.Contains(string(body), "probe_blocked") {
			t.Fatalf("status %d body %s", resp.StatusCode, body)
		}
		if len(find(evs, "http_post")) != 0 || len(find(evs, "pre_llm")) != 0 {
			t.Errorf("expected no http_post and no LLM hooks after a later plugin short-circuits: %v", hookNames(evs))
		}
		if len(find(evs, "resp_headers")) != 1 || resp.Header.Get("X-Jev-Probe") != "1" {
			t.Errorf("ResponseHeadersHook should still run for our plugin")
		}
	})

	t.Run("own_pre_hook_short_circuit_sets_headers", func(t *testing.T) {
		resp, _, m := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe G", false, nil), with(map[string]string{"x-probe-precut": "1"}))
		evs := probe.EventsFor(m)
		t.Logf("OBSERVED own short-circuit (status %d): %v", resp.StatusCode, hookNames(evs))
		if resp.StatusCode != 418 || resp.Header.Get("X-Jev-Probe") != "1" || resp.Header.Get("Content-Type") != "application/json" {
			t.Errorf("status %d headers %v", resp.StatusCode, resp.Header)
		}
		if len(find(evs, "http_post")) != 0 {
			t.Errorf("http_post ran after own short-circuit")
		}
	})

	t.Run("guard_short_circuit_in_pre_llm_blocks_fallbacks", func(t *testing.T) {
		resp, body, m := chat(testutil.ChatJSON("mockllm/strong-pro", "probe H", false,
			map[string]any{"probe_rewrite": map[string]any{"fallbacks": []string{"mockllm/cheap-mini"}}}), auth)
		evs := probe.EventsFor(m)
		t.Logf("OBSERVED pre_llm guard (status %d): %v body=%s", resp.StatusCode, hookNames(evs), body)
		if resp.StatusCode != 403 || !strings.Contains(string(body), "route_not_approved") {
			t.Fatalf("status %d body %s", resp.StatusCode, body)
		}
		if recs := st.Mock.Requests("probe-" + m); len(recs) != 0 {
			t.Errorf("guarded attempt reached provider: %+v", recs)
		}
		if n := len(find(evs, "pre_llm")); n != 1 {
			t.Errorf("fallback ran after AllowFallbacks=false short-circuit (%d pre_llm)", n)
		}
	})

	t.Run("request_id_override_gives_distinct_log_ids", func(t *testing.T) {
		h := with(map[string]string{"x-request-id": "client-dup"})
		_, _, m1 := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe I1", false, nil), h)
		_, _, m2 := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe I2", false, nil), h)
		r1, _ := waitLog(t, st, "probe-"+m1)
		r2, _ := waitLog(t, st, "probe-"+m2)
		if r1.ID == r2.ID {
			t.Fatalf("two requests with the same client x-request-id share a log id %q", r1.ID)
		}
		if rows, _ := queryLogs(st, url.Values{"request_id": {"client-dup"}}); len(rows) != 0 {
			t.Errorf("client-supplied request id still used for %d log rows", len(rows))
		}
	})

	t.Run("auth_missing_vk_and_model_not_allowed", func(t *testing.T) {
		resp, body, _ := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe J0", false, nil), nil)
		t.Logf("OBSERVED no credential: status %d body %s", resp.StatusCode, body)
		if resp.StatusCode != 401 {
			t.Errorf("missing VK status %d, want 401", resp.StatusCode)
		}
		narrow := st.CreateVK("probe-narrow", []string{"cheap-mini"})
		resp, body, m := chat(testutil.ChatJSON("mockllm/std-plus", "probe J1", false, nil), map[string]string{"Authorization": "Bearer " + narrow.Value})
		evs := probe.EventsFor(m)
		t.Logf("OBSERVED model not allowed by VK: status %d %v body %s", resp.StatusCode, hookNames(evs), body)
		if resp.StatusCode != 403 {
			t.Errorf("model outside VK scope status %d, want 403", resp.StatusCode)
		}
		pre, post := find(evs, "pre_llm"), find(evs, "post_llm")
		if len(pre) != 1 || len(post) != 1 || post[0].Status != 403 {
			t.Errorf("pre_builtin order: our PreLLMHook must run before governance and our PostLLMHook must see its 403; pre=%+v post=%+v", pre, post)
		}
		if recs := st.Mock.Requests("probe-" + m); len(recs) != 0 {
			t.Errorf("governance-blocked attempt reached provider: %+v", recs)
		}
	})

	t.Run("logs_api_fields_cost_dimensions_and_fallback_rows", func(t *testing.T) {
		rowA, raw := waitLog(t, st, "probe-"+markerA)
		t.Logf("OBSERVED log row A: %s", truncate(raw, 1500))
		if rowA.Provider != "mockllm" || rowA.Model != "std-plus" || rowA.Status != "success" || rowA.VirtualKeyID != vk.ID {
			t.Errorf("row A identity fields = %+v", rowA)
		}
		recs := st.Mock.Requests("probe-" + markerA)
		m, _ := st.Registry.Get("mockllm/std-plus")
		wantCost := float64(int64(recs[0].PromptTokens)*m.Price.InputMicroUSDPerMTok+int64(recs[0].CompletionTokens)*m.Price.OutputMicroUSDPerMTok) / 1e12
		if rowA.Cost == nil || math.Abs(*rowA.Cost-wantCost) > 1e-12 {
			t.Errorf("bifrost cost %v, want registry price x mock usage = %v", rowA.Cost, wantCost)
		}
		if rowA.TokenUsage == nil || rowA.TokenUsage.CompletionTokens != recs[0].CompletionTokens || rowA.TokenUsage.PromptTokens != recs[0].PromptTokens {
			t.Errorf("token usage = %+v, mock = %+v", rowA.TokenUsage, recs[0])
		}
		if rowA.Metadata["jev_request_id"] != "probe-"+markerA {
			t.Errorf("dimension set in PreLLMHook missing from log metadata: %v", rowA.Metadata)
		}
		// 列表接口不返回 routing_engine_logs；Bifrost 控制台的日志详情走单条接口。
		var single logRow
		var singleRaw json.RawMessage
		st.Admin(http.MethodGet, "/api/logs/probe-"+markerA, nil, &singleRaw)
		_ = json.Unmarshal(singleRaw, &single)
		t.Logf("OBSERVED routing_engine_logs: list=%q single=%q", rowA.RoutingEngineLogs, single.RoutingEngineLogs)
		if !strings.Contains(single.RoutingEngineLogs, "probe gate for "+markerA) {
			t.Errorf("routing engine log appended in HTTPTransportPreHook missing: %q", single.RoutingEngineLogs)
		}
		if !strings.Contains(single.RoutingEngineLogs, "probe decision for "+markerA) {
			t.Errorf("routing engine log missing from single-log API: %s", truncate(singleRaw, 600))
		}
		rowB, _ := waitLog(t, st, "probe-"+markerB)
		if rowB.FallbackIndex != 0 || rowB.Status != "error" {
			t.Errorf("primary row B = %+v", rowB)
		}
		var children []logRow
		testutil.Eventually(t, 30*time.Second, "fallback rows for B", func() bool {
			children, _ = queryLogs(st, url.Values{"parent_request_id": {"probe-" + markerB}})
			return len(children) >= 1
		})
		t.Logf("OBSERVED fallback rows for B: %+v", children)
		if children[0].FallbackIndex != 1 || children[0].ParentRequestID == nil || *children[0].ParentRequestID != "probe-"+markerB {
			t.Errorf("fallback row = %+v", children[0])
		}
	})

	t.Run("content_not_persisted", func(t *testing.T) {
		secret := "JEVSECRET-" + strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
		_, _, m := chat(testutil.ChatJSON("mockllm/cheap-mini", "probe L "+secret, false, nil), auth)
		row, raw := waitLog(t, st, "probe-"+m)
		if strings.Contains(string(raw), secret) {
			t.Errorf("/api/logs response contains prompt content")
		}
		if row.TokenUsage == nil || row.Cost == nil {
			t.Errorf("tokens/cost missing on content-free row: %+v", row)
		}
		for _, name := range []string{"logs.db", "logs.db-wal", "config.db", "config.db-wal"} {
			data, err := os.ReadFile(filepath.Join(st.AppDir, name))
			if err == nil && bytes.Contains(data, []byte(secret)) {
				t.Errorf("%s contains prompt content", name)
			}
		}
	})

	t.Run("admin_get_returns_vk_plaintext", func(t *testing.T) {
		var out struct {
			VirtualKey testutil.VK `json:"virtual_key"`
		}
		if status := st.Admin(http.MethodGet, "/api/governance/virtual-keys/"+vk.ID, nil, &out); status != 200 {
			t.Fatalf("status %d", status)
		}
		if out.VirtualKey.Value != vk.Value {
			t.Errorf("admin GET did not return the VK plaintext (reveal protocol relies on it)")
		}
	})
}

func tail(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}
