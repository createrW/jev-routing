package controlplane

import "testing"

// 问答接口：提问、会话只给本人、转人工、AI 管理员的运营看板与转交、限频（R20、AE9）。
func TestSupportEndpoints(t *testing.T) {
	c := newCP(t)
	code, out, _ := c.call("alice", "POST", "/support/ask", map[string]any{"question": "公司的报销流程是什么"})
	if code != 200 || out["intent"] != "unknown" || out["offer_handoff"] != true || out["thread_id"] == "" {
		t.Fatalf("ask: %d %v", code, out)
	}
	thread := out["thread_id"].(string)
	if code, out, _ := c.call("alice", "POST", "/support/ask", map[string]any{"thread_id": thread, "question": "今天的额度还剩多少？"}); code != 200 || out["intent"] != "quota_today" {
		t.Fatalf("follow-up: %d %v", code, out)
	}
	if code, _, _ := c.call("amy", "POST", "/support/ask", map[string]any{"thread_id": thread, "question": "hi"}); code != 404 {
		t.Fatalf("someone else's thread: %d", code)
	}
	if code, out, _ := c.call("alice", "POST", "/support/ask", map[string]any{"question": "  "}); code != 400 || errCode(out) != "invalid_request" {
		t.Fatalf("empty question: %d %v", code, out)
	}
	if code, out, _ := c.call("frank", "POST", "/support/ask", map[string]any{"question": "hi"}); code != 403 || errCode(out) != "not_ai_user" {
		t.Fatalf("finance without department: %d %v", code, out)
	}
	_, threads, _ := c.call("alice", "GET", "/support/threads", nil)
	if items := threads["items"].([]any); len(items) != 1 || len(items[0].(map[string]any)["messages"].([]any)) != 4 {
		t.Fatalf("alice's threads = %v", threads)
	}
	if _, others, _ := c.call("amy", "GET", "/support/threads", nil); len(others["items"].([]any)) != 0 {
		t.Fatalf("amy sees alice's threads: %v", others)
	}
	if code, _, _ := c.call("amy", "POST", "/support/threads/"+thread+"/escalate", map[string]any{}); code != 404 {
		t.Fatalf("someone else escalating: %d", code)
	}
	code, esc, _ := c.call("alice", "POST", "/support/threads/"+thread+"/escalate", map[string]any{"note": "需要行政帮忙"})
	if code != 200 || esc["status"] != "pending" {
		t.Fatalf("escalate: %d %v", code, esc)
	}
	if code, _, _ := c.call("alice", "GET", "/admin/support", nil); code != 403 {
		t.Fatalf("an employee opening the support admin view: %d", code)
	}
	code, view, _ := c.call("olivia", "GET", "/admin/support", nil)
	if code != 200 || view["pending_escalations"] != float64(1) || view["questions"] != float64(2) {
		t.Fatalf("admin view: %d %v", code, view)
	}
	code, done, _ := c.call("olivia", "POST", "/admin/support/escalations/"+esc["id"].(string)+"/handoff", map[string]any{"external_ref": "OA-2026-001"})
	if code != 200 || done["status"] != "handed_off" || done["external_ref"] != "OA-2026-001" {
		t.Fatalf("handoff: %d %v", code, done)
	}
	if code, out, _ := c.call("root", "POST", "/admin/support/escalations/"+esc["id"].(string)+"/handoff", map[string]any{}); code != 409 || errCode(out) != "conflict" {
		t.Fatalf("second handoff: %d %v", code, out)
	}
	// 一分钟内第 21 个问题返回 429 与 Retry-After（alice 已经问了 3 个，含一个空问题被拒之前已计数）。
	limited := false
	for i := 0; i < 25 && !limited; i++ {
		code, out, h := c.call("alice", "POST", "/support/ask", map[string]any{"question": "你好"})
		if code == 429 {
			if errCode(out) != "rate_limited" || h.Get("Retry-After") == "" {
				t.Fatalf("rate limited response: %v %v", out, h)
			}
			limited = true
		}
	}
	if !limited {
		t.Fatal("asking was never rate limited")
	}
}
