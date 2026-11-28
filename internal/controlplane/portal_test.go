package controlplane

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"jevrouting/internal/store"
)

func teamIDs(out map[string]any) string {
	var ids []string
	for _, t := range out["teams"].([]any) {
		ids = append(ids, t.(map[string]any)["team_id"].(string))
	}
	return strings.Join(ids, ",")
}

// AE10：团队负责人只看本团队，部门负责人看本部门各团队，企业管理层看全部团队。
func TestTeamUsageFollowsTheManagerScope(t *testing.T) {
	c := newCP(t)
	ga := c.defaultKey("alice")
	gc := c.defaultKey("carol")
	c.seedRequest(ga, "alice", "platform", "mockllm/cheap-mini", 50)
	c.seedRequest(gc, "carol", "research", "mockllm/cheap-mini", 50)
	// 空的团队 id 是部门里不属于任何团队的人（例如部门负责人自己）；按部门、团队排序。
	for who, want := range map[string]string{
		"erin":  "infra",
		"hank":  "nlp",
		"bob":   ",infra,web",
		"dan":   ",nlp",
		"grace": ",infra,web,,nlp",
	} {
		code, out, _ := c.call(who, "GET", "/usage/teams", nil)
		if code != 200 {
			t.Fatalf("%s: %d %v", who, code, out)
		}
		if got := teamIDs(out); got != want {
			t.Errorf("%s sees teams %q, want %q", who, got, want)
		}
	}
	_, out, _ := c.call("erin", "GET", "/usage/teams?days=3", nil)
	infra := out["teams"].([]any)[0].(map[string]any)
	days := infra["days"].([]any)
	if len(days) != 3 || days[2].(map[string]any)["settled_micros"].(float64) <= 0 {
		t.Fatalf("infra days = %v", days)
	}
	members := map[string]bool{}
	for _, m := range infra["members"].([]any) {
		members[m.(map[string]any)["principal_id"].(string)] = true
	}
	if !members["alice"] || !members["erin"] || !members["devin"] || members["carol"] || members["amy"] {
		t.Fatalf("infra members = %v", members)
	}
	for _, q := range []string{"?days=0", "?days=32", "?days=abc"} {
		if code, _, _ := c.call("erin", "GET", "/usage/teams"+q, nil); code != 400 {
			t.Errorf("days %s: %d", q, code)
		}
	}
	if code, _, _ := c.call("bob", "GET", "/usage/teams?team_id=nlp", nil); code != 404 {
		t.Errorf("a department head asking for another department's team: %d", code)
	}
	if code, out, _ := c.call("grace", "GET", "/usage/teams?department_id=research", nil); code != 200 || teamIDs(out) != ",nlp" {
		t.Errorf("executive narrowing to research: %d %v", code, out)
	}
	for _, who := range []string{"alice", "olivia", "devin", "frank", "root"} {
		if code, _, _ := c.call(who, "GET", "/usage/teams", nil); code != 403 {
			t.Errorf("%s team usage: %d", who, code)
		}
	}
}

func TestPersonalQuotaAndUsage(t *testing.T) {
	c := newCP(t)
	ga := c.defaultKey("alice")
	_, cost := c.seedRequest(ga, "alice", "platform", "mockllm/cheap-mini", 50)
	code, out, _ := c.call("alice", "GET", "/me/quota", nil)
	q := out["quota"].(map[string]any)
	if code != 200 || q["limit_micros"] != float64(25_000_000) || q["settled_micros"] != float64(cost) || out["timezone"] != "UTC" {
		t.Fatalf("quota: %d %v", code, out)
	}
	code, out, _ = c.call("alice", "GET", "/me/usage?days=7", nil)
	items := out["items"].([]any)
	if code != 200 || len(items) != 7 || items[6].(map[string]any)["settled_micros"] != float64(cost) {
		t.Fatalf("usage: %d %v", code, out)
	}
	for _, q := range []string{"?days=0", "?days=32"} {
		if code, _, _ := c.call("alice", "GET", "/me/usage"+q, nil); code != 400 {
			t.Errorf("days %s: %d", q, code)
		}
	}
	if code, out, _ := c.call("frank", "GET", "/me/quota", nil); code != 403 || errCode(out) != "not_ai_user" {
		t.Errorf("finance without department: %d %v", code, out)
	}
	if code, _, _ := c.call("grace", "GET", "/me/keys", nil); code != 403 {
		t.Errorf("executive personal keys: %d", code)
	}
}

// Key 分配总览包含签发失败的任务；停用与重新开通写审计并反映在总览里（R18、AE7）。
func TestAdminKeysSuspendAndReprovision(t *testing.T) {
	c := newCP(t)
	c.defaultKey("alice")
	// carol 的默认 Key 签发失败（Bifrost 不可用），任务留在队列里。
	rep, err := c.robot.ProvisionPrincipal(context.Background(), "carol")
	if err != nil || len(rep.Issued) != 1 {
		t.Fatalf("provision carol: %v %v", rep, err)
	}
	c.admin.failCreate = true
	_ = c.robot.IssueNow(context.Background(), rep.Issued[0])
	c.admin.failCreate = false

	code, out, _ := c.call("olivia", "GET", "/admin/keys", nil)
	if code != 200 {
		t.Fatalf("admin keys: %d %v", code, out)
	}
	byID := map[string]map[string]any{}
	for _, it := range out["items"].([]any) {
		m := it.(map[string]any)
		byID[m["id"].(string)] = m
	}
	if len(byID["alice"]["keys"].([]any)) != 1 || byID["alice"]["quota_today"] == nil || byID["frank"]["ai_user"] != false {
		t.Fatalf("items = %v", out["items"])
	}
	tasks := out["tasks"].([]any)
	if len(tasks) != 1 || tasks[0].(map[string]any)["principal_id"] != "carol" || tasks[0].(map[string]any)["last_error"] == nil {
		t.Fatalf("failing tasks = %v", tasks)
	}
	if code, _, _ := c.call("olivia", "POST", "/admin/principals/alice/suspend", map[string]any{}); code != 400 {
		t.Fatalf("suspend without a reason: %d", code)
	}
	code, out, _ = c.call("olivia", "POST", "/admin/principals/alice/suspend", map[string]any{"reason": "离职交接"})
	if code != 200 || out["changed"] != true || len(out["revoked"].([]any)) != 1 {
		t.Fatalf("suspend: %d %v", code, out)
	}
	_, keys, _ := c.call("root", "GET", "/admin/keys", nil)
	for _, it := range keys["items"].([]any) {
		m := it.(map[string]any)
		if m["id"] == "alice" && (m["ai_suspended"] != true || m["suspended_reason"] != "离职交接") {
			t.Fatalf("alice after suspension = %v", m)
		}
	}
	if code, out, _ := c.call("alice", "GET", "/me", nil); code != 200 || out["ai_suspended"] != true {
		t.Fatalf("alice's /me after suspension: %d %v", code, out)
	}
	code, out, _ = c.call("olivia", "POST", "/admin/principals/alice/reprovision", map[string]any{"reason": "交接完成"})
	if code != 200 || len(out["issued"].([]any)) != 1 {
		t.Fatalf("reprovision: %d %v", code, out)
	}
	if code, out, _ := c.call("olivia", "POST", "/admin/principals/frank/reprovision", map[string]any{"reason": "x"}); code != 409 || errCode(out) != "not_ai_user" {
		t.Fatalf("reprovision of a non-AI user: %d %v", code, out)
	}
	if code, _, _ := c.call("olivia", "POST", "/admin/principals/nobody/suspend", map[string]any{"reason": "x"}); code != 404 {
		t.Fatalf("suspend unknown principal: %d", code)
	}
	var audits int
	c.st.R.QueryRow(`SELECT count(*) FROM audit_log WHERE object_id = 'alice' AND action IN ('principal.suspend', 'principal.reprovision') AND actor_id = 'olivia'`).Scan(&audits)
	if audits != 2 {
		t.Fatalf("suspend/reprovision audits = %d", audits)
	}
}

// 异常看板：每个类别一条，计数与解释正确（R19）。
func TestAnomaliesAreCategorisedAndExplained(t *testing.T) {
	c := newCP(t)
	ga := c.defaultKey("alice")
	now := store.Millis(time.Now())
	insert := func(id, decision, rejectCode, target, served string, attempts int, settlement, routeSource string) {
		t.Helper()
		if _, err := c.st.W.Exec(`INSERT INTO request_traces (jev_request_id, grant_id, principal_id, team_id, department_id, received_at, endpoint, stream,
			target_model, served_model, attempts_count, settlement_state, route_source, decision, reject_code, reject_status)
			VALUES (?, ?, 'alice', 'infra', 'platform', ?, '/v1/chat/completions', 0, nullif(?, ''), nullif(?, ''), ?, nullif(?, ''), nullif(?, ''), ?, nullif(?, ''), ?)`,
			id, ga, now, target, served, attempts, settlement, routeSource, decision, rejectCode, map[bool]any{true: 402, false: nil}[decision == "rejected"]); err != nil {
			t.Fatal(err)
		}
	}
	insert("t-quota", "rejected", "daily_quota_exhausted", "", "", 0, "", "")
	insert("t-model", "rejected", "model_not_permitted", "", "", 0, "", "")
	insert("t-upstream", "admitted", "", "mockllm/std-plus", "", 2, "released", "static")
	insert("t-fallback", "admitted", "", "mockllm/std-plus", "mockllm/cheap-mini", 2, "settled", "jev")
	insert("t-jev", "admitted", "", "mockllm/cheap-mini", "mockllm/cheap-mini", 1, "settled", "static_fallback")
	insert("t-unknown", "admitted", "", "mockllm/cheap-mini", "mockllm/cheap-mini", 1, "provisional", "jev")
	insert("t-normal", "admitted", "", "mockllm/cheap-mini", "mockllm/cheap-mini", 1, "settled", "jev")
	code, out, _ := c.call("olivia", "GET", "/admin/anomalies?days=1", nil)
	if code != 200 {
		t.Fatalf("anomalies: %d %v", code, out)
	}
	counts := out["counts"].(map[string]any)
	for cat, want := range map[string]float64{"quota_exhausted": 1, "model_not_permitted": 1, "upstream_failed": 1, "served_by_fallback": 1,
		"jev_fallback": 1, "usage_unknown": 1, "budget_insufficient": 0} {
		if counts[cat] != want {
			t.Errorf("count %s = %v, want %v", cat, counts[cat], want)
		}
	}
	recent := out["recent"].([]any)
	if len(recent) != 6 {
		t.Fatalf("recent = %d items, want 6 (the normal request is not an anomaly)", len(recent))
	}
	for _, r := range recent {
		e := r.(map[string]any)["explanation"].(map[string]any)
		if e["text"] == "" || e["title"] == "" {
			t.Fatalf("explanation = %v", e)
		}
		if r.(map[string]any)["jev_request_id"] == "t-quota" && !strings.Contains(e["text"].(string), "刷新") {
			t.Fatalf("quota explanation must say when it resets: %v", e)
		}
	}
	// 员工打开自己被拒的请求，详情里有同样的白话解释，但没有路由细节。
	_, d, _ := c.call("alice", "GET", "/requests/t-quota", nil)
	tr := d["trace"].(map[string]any)
	if tr["explanation"].(map[string]any)["category"] != "quota_exhausted" || tr["route_source"] != nil {
		t.Fatalf("alice's view of her rejected request = %v", tr)
	}
	if code, _, _ := c.call("olivia", "GET", "/admin/anomalies?days=40", nil); code != 400 {
		t.Fatalf("days over the maximum: %d", code)
	}
}

// 重查询共享并发名额：名额用尽时立即返回 503 与 Retry-After（KTD15）。
func TestHeavyQueriesShareABoundedPool(t *testing.T) {
	c := newCP(t)
	for i := 0; i < cap(c.srv.heavy); i++ {
		c.srv.heavy <- struct{}{}
	}
	code, out, h := c.call("frank", "GET", "/costs/departments", nil)
	if code != 503 || errCode(out) != "busy" || h.Get("Retry-After") == "" {
		t.Fatalf("saturated heavy pool: %d %v %v", code, out, h)
	}
	// 普通查询不受影响。
	if code, _, _ := c.call("alice", "GET", "/me", nil); code != 200 {
		t.Fatalf("a light query while heavy queries are saturated: %d", code)
	}
	<-c.srv.heavy
	if code, _, _ := c.call("frank", "GET", "/costs/departments", nil); code != 200 {
		t.Fatalf("heavy query after a slot frees up: %d", code)
	}
	for len(c.srv.heavy) > 0 {
		<-c.srv.heavy
	}
}

// 每个控制面响应都带 X-Request-Id：合法的传入 ID 被沿用，含控制字符或超长的被替换（KTD15）。
func TestEveryResponseCarriesARequestID(t *testing.T) {
	c := newCP(t)
	do := func(id string) string {
		req := httptest.NewRequest("GET", APIPrefix+"/me", nil)
		req.Header.Set("Authorization", "Bearer "+token("alice"))
		if id != "" {
			req.Header.Set(HeaderRequestID, id)
		}
		rec := httptest.NewRecorder()
		c.srv.ServeHTTP(rec, req)
		return rec.Header().Get(HeaderRequestID)
	}
	if got := do("trace-123.abc_X"); got != "trace-123.abc_X" {
		t.Errorf("valid incoming id was replaced: %q", got)
	}
	for _, bad := range []string{"bad\nid", strings.Repeat("a", 65), "spaces are bad", "中文"} {
		if got := do(bad); got == bad || got == "" {
			t.Errorf("incoming id %q was kept or dropped: %q", bad, got)
		}
	}
	if got := do(""); got == "" {
		t.Error("a request without an id must get one")
	}
	// 错误响应与未登录的响应也有。
	_, _, h := c.call("", "GET", "/me", nil)
	if h.Get(HeaderRequestID) == "" {
		t.Error("401 responses must carry a request id")
	}
	_, _, h = c.call("alice", "GET", "/nope", nil)
	if h.Get(HeaderRequestID) == "" {
		t.Error("404 responses must carry a request id")
	}
}
