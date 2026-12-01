package controlplane

import (
	"strings"
	"testing"
)

// 路由细节字段（KTD10）：只有开发人员与平台管理员能看到。
var routingTraceKeys = []string{"strategy", "route_source", "route_reason", "desired_tier", "fallbacks"}
var routingDetailKeys = []string{"candidates", "jev", "jev_content_sent", "jev_chars_sent", "routing_cost_micros"}

func TestTraceFieldsAreFilteredByRole(t *testing.T) {
	c := newCP(t)
	ga := c.defaultKey("alice")
	r1, _ := c.seedRequest(ga, "alice", "platform", "mockllm/cheap-mini", 50)

	cases := []struct {
		who            string
		routing, links bool
	}{
		{"alice", false, false}, // 员工（本人）
		{"erin", false, false},  // 团队负责人（同一团队）
		{"bob", false, false},   // 部门负责人
		{"grace", false, false}, // 企业管理层
		{"olivia", false, true}, // AI 管理员：有 Bifrost 日志链接，没有路由细节
		{"devin", true, true},   // 开发人员
		{"root", true, true},    // 平台管理员
	}
	for _, tc := range cases {
		code, d, _ := c.call(tc.who, "GET", "/requests/"+r1, nil)
		if code != 200 {
			t.Fatalf("%s: GET /requests/%s = %d %v", tc.who, r1, code, d)
		}
		trace := d["trace"].(map[string]any)
		for _, k := range routingTraceKeys {
			if _, ok := trace[k]; ok != tc.routing {
				t.Errorf("%s: trace field %s present = %v, want %v", tc.who, k, ok, tc.routing)
			}
		}
		for _, k := range routingDetailKeys {
			if _, ok := d[k]; ok != tc.routing {
				t.Errorf("%s: detail field %s present = %v, want %v", tc.who, k, ok, tc.routing)
			}
		}
		// 结果字段对所有能看到请求的角色都在。
		for _, k := range []string{"decision", "target_model", "served_model", "cost_micros", "settlement_state", "latency_ms"} {
			if _, ok := trace[k]; !ok {
				t.Errorf("%s: result field %s missing", tc.who, k)
			}
		}
		attempts := d["attempts"].([]any)
		if len(attempts) != 1 {
			t.Fatalf("%s: attempts = %v", tc.who, attempts)
		}
		_, hasLink := attempts[0].(map[string]any)["bifrost_log_url"]
		if hasLink != tc.links {
			t.Errorf("%s: bifrost_log_url present = %v, want %v", tc.who, hasLink, tc.links)
		}
		if tc.routing && trace["route_reason"] != "default" {
			t.Errorf("%s: route_reason = %v", tc.who, trace["route_reason"])
		}

		// 列表接口同样过滤。
		code, list, _ := c.call(tc.who, "GET", "/requests?request_id="+r1, nil)
		items, _ := list["items"].([]any)
		if code != 200 || len(items) != 1 {
			t.Fatalf("%s: list = %d %v", tc.who, code, list)
		}
		for _, k := range routingTraceKeys {
			if _, ok := items[0].(map[string]any)[k]; ok != tc.routing {
				t.Errorf("%s: list field %s present = %v, want %v", tc.who, k, ok, tc.routing)
			}
		}
	}
}

func TestRequestScopeFollowsTheOrganisation(t *testing.T) {
	c := newCP(t)
	ga := c.defaultKey("alice")
	gm := c.defaultKey("amy")
	gc := c.defaultKey("carol")
	rAlice, _ := c.seedRequest(ga, "alice", "platform", "mockllm/cheap-mini", 10) // infra
	rAmy, _ := c.seedRequest(gm, "amy", "platform", "mockllm/cheap-mini", 10)     // web
	rCarol, _ := c.seedRequest(gc, "carol", "research", "mockllm/cheap-mini", 10) // nlp

	ids := func(who, q string) (int, string) {
		code, out, _ := c.call(who, "GET", "/requests"+q, nil)
		var got []string
		items, _ := out["items"].([]any)
		for _, it := range items {
			got = append(got, it.(map[string]any)["jev_request_id"].(string))
		}
		return code, strings.Join(got, ",")
	}
	join := func(xs ...string) string {
		// 列表按 id 倒序（UUIDv7 按时间有序）。
		out := make([]string, len(xs))
		for i := range xs {
			out[i] = xs[len(xs)-1-i]
		}
		return strings.Join(out, ",")
	}
	for who, want := range map[string]string{
		"alice":  join(rAlice),               // 员工：本人
		"amy":    join(rAmy),                 // 员工：本人
		"erin":   join(rAlice),               // 团队负责人：本团队（infra）
		"hank":   join(rCarol),               // 团队负责人：本团队（nlp）
		"bob":    join(rAlice, rAmy),         // 部门负责人：本部门
		"dan":    join(rCarol),               // 部门负责人：本部门
		"grace":  join(rAlice, rAmy, rCarol), // 企业管理层：全部
		"devin":  join(rAlice, rAmy, rCarol), // 开发人员：全部
		"olivia": join(rAlice, rAmy, rCarol), // AI 管理员：全部
	} {
		if code, got := ids(who, ""); code != 200 || got != want {
			t.Errorf("%s sees %q (%d), want %q", who, got, code, want)
		}
	}
	// “我的请求”只看本人的，即使范围更大。
	if code, got := ids("bob", "?mine=1"); code != 200 || got != "" {
		t.Errorf("bob mine=1: %d %q, want none", code, got)
	}
	if code, got := ids("alice", "?mine=1"); code != 200 || got != rAlice {
		t.Errorf("alice mine=1: %d %q", code, got)
	}
	// 范围之外：404；没有任何范围（不属于部门的财务）：403。
	for _, tc := range []struct{ who, id string }{{"amy", rAlice}, {"hank", rAlice}, {"erin", rAmy}, {"dan", rAmy}, {"alice", rCarol}} {
		if code, _, _ := c.call(tc.who, "GET", "/requests/"+tc.id, nil); code != 404 {
			t.Errorf("%s reading %s: %d, want 404", tc.who, tc.id, code)
		}
	}
	if code, out, _ := c.call("frank", "GET", "/requests", nil); code != 403 || errCode(out) != "no_data_scope" {
		t.Errorf("finance request list: %d %v", code, out)
	}
	if code, out, _ := c.call("frank", "GET", "/requests/"+rAlice, nil); code != 403 || errCode(out) != "no_data_scope" {
		t.Errorf("finance request detail: %d %v", code, out)
	}

	// 无部门角色（如财务 frank）发起的本人 BYOK 请求可通过 ?mine=1 与本人详情查询，仍禁止查看他人或全量请求。
	rFrank := "req-byok-frank-1"
	if _, err := c.st.W.Exec(`INSERT INTO request_traces (jev_request_id, grant_id, principal_id, department_id, received_at, endpoint, stream, decision, cost_unknown, connection_id)
		VALUES (?, NULL, 'frank', NULL, ?, '/v1/chat/completions', 0, 'admitted', 1, NULL)`, rFrank, c.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := c.call("frank", "GET", "/requests/"+rFrank, nil); code != 200 {
		t.Errorf("finance own BYOK request detail = %d, want 200", code)
	}
	if code, got := ids("frank", "?mine=1"); code != 200 || got != rFrank {
		t.Errorf("finance mine=1 = %d %q, want %s", code, got, rFrank)
	}
}

func TestMeReturnsCapabilitiesForEachRole(t *testing.T) {
	c := newCP(t)
	for who, want := range map[string]string{
		"alice":  "personal",
		"erin":   "approve,personal,requests,team_usage",
		"bob":    "approve,personal,requests,team_usage",
		"grace":  "approve,requests,team_usage",
		"olivia": "anomalies,audit,bifrost_logs,key_admin,reconcile,requests,support_ops",
		"devin":  "bifrost_logs,dev_overview,personal,requests,routing_detail",
		"frank":  "costs",
		"root":   "anomalies,audit,bifrost_logs,costs,dev_overview,key_admin,reconcile,requests,routing_detail,support_ops",
	} {
		code, out, _ := c.call(who, "GET", "/me", nil)
		if code != 200 {
			t.Fatalf("%s /me: %d %v", who, code, out)
		}
		var got []string
		for _, c := range out["capabilities"].([]any) {
			got = append(got, c.(string))
		}
		if strings.Join(got, ",") != want {
			t.Errorf("%s capabilities = %v, want %s", who, got, want)
		}
		if aiUser := strings.Contains(want, "personal"); out["ai_user"] != aiUser {
			t.Errorf("%s ai_user = %v, want %v", who, out["ai_user"], aiUser)
		}
	}
	code, out, _ := c.call("erin", "GET", "/me", nil)
	if code != 200 || out["team_id"] != "infra" || out["team_name"] != "基础设施组" || out["department_name"] != "平台" || out["timezone"] != "UTC" {
		t.Errorf("erin /me = %v", out)
	}
	// 企业管理层没有个人页面：个人接口被路由层拒绝。
	if code, out, _ := c.call("grace", "POST", "/grants/x/reveal", nil); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("executive reveal: %d %v", code, out)
	}
	// 不属于部门的人不是 AI 用户：个人接口由处理函数拒绝。
	if code, out, _ := c.call("frank", "POST", "/approval-requests", map[string]any{}); code != 403 || errCode(out) != "not_ai_user" {
		t.Errorf("finance without department applying: %d %v", code, out)
	}
}
