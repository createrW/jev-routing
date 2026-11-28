package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"jevrouting/internal/approval"
	"jevrouting/internal/ledger"
	"jevrouting/internal/pricing"
	"jevrouting/internal/store"
)

// seedUnknown 经真实账本制造一个断连后 usage 未知的请求（已交付 20 个 token）。
func (c *cp) seedUnknown(grantID, model string) string {
	c.t.Helper()
	ctx := context.Background()
	m, _ := c.reg.Get(model)
	id := store.NewID()
	chain := []ledger.ChainAttempt{{Model: model, Price: m.Price, MaxOutputTokens: 256}}
	w := pricing.ReserveMicros(100, []pricing.AttemptBound{{Price: m.Price, MaxOutputTokens: 256}}, 64)
	if _, err := c.led.Admit(ctx, ledger.AdmitRequest{ReservationID: id, GrantID: grantID, DesiredTier: string(m.Tier),
		Candidates:      []ledger.Candidate{{Model: model, Tier: string(m.Tier), Chain: chain, ReserveMicros: w}},
		PromptTokensEst: 100, MaxOutputTokens: 256, TailAllowanceTokens: 64}); err != nil {
		c.t.Fatal(err)
	}
	if err := c.led.RegisterAttempt(ctx, ledger.AttemptStart{ReservationID: id, AttemptNo: 0, Model: model}); err != nil {
		c.t.Fatal(err)
	}
	d := int64(20)
	if _, err := c.led.Finalize(ctx, ledger.FinalizeRequest{ReservationID: id, Attempts: []ledger.AttemptEvidence{{AttemptNo: 0,
		UsageState: ledger.UsageAmbiguous, Outcome: "client_disconnect", StatusCode: 499, DeliveredOutputTokensEst: &d}}}); err != nil {
		c.t.Fatal(err)
	}
	return id
}

func TestReconciliationEndpoints(t *testing.T) {
	c := newCP(t)
	gid := c.defaultKey("alice")
	r1 := c.seedUnknown(gid, "mockllm/std-plus")
	r2 := c.seedUnknown(gid, "mockllm/std-plus")

	for _, who := range []string{"alice", "bob", "frank"} {
		if code, _, _ := c.call(who, "GET", "/reconciliation", nil); code != 403 {
			t.Fatalf("%s reconciliation list: %d", who, code)
		}
		if code, _, _ := c.call(who, "POST", "/reconciliation/run", nil); code != 403 {
			t.Fatalf("%s reconciliation run: %d", who, code)
		}
	}
	code, list, _ := c.call("olivia", "GET", "/reconciliation?status=open&kind=usage_unknown", nil)
	items, _ := list["items"].([]any)
	if code != 200 || len(items) != 2 {
		t.Fatalf("open items: %d %v", code, list)
	}
	code, run, _ := c.call("root", "POST", "/reconciliation/run", nil)
	if code != 200 || run["report"].(map[string]any)["provisional"] != float64(2) {
		t.Fatalf("run: %d %v", code, run)
	}
	_, list, _ = c.call("olivia", "GET", "/reconciliation?reservation_id="+r1, nil)
	item := list["items"].([]any)[0].(map[string]any)
	if item["reservation_state"] != ledger.StateProvisional || item["status"] != "open" {
		t.Fatalf("item after provisional: %v", item)
	}
	itemID := item["id"].(string)
	provisional := int64(item["settled_micros"].(float64))

	if code, _, _ := c.call("olivia", "POST", "/reconciliation/"+itemID+"/adjust", map[string]any{"amount_micros": -10}); code != 400 {
		t.Fatalf("adjust without reason: %d", code)
	}
	if code, _, _ := c.call("olivia", "POST", "/reconciliation/"+itemID+"/adjust", map[string]any{"reason": "x"}); code != 400 {
		t.Fatalf("adjust without amount: %d", code)
	}
	if code, _, _ := c.call("olivia", "POST", "/reconciliation/"+itemID+"/accept", map[string]any{"reason": "x", "amount_micros": 5}); code != 400 {
		t.Fatalf("accept with an amount: %d", code)
	}
	code, adj, _ := c.call("olivia", "POST", "/reconciliation/"+itemID+"/adjust", map[string]any{"reason": "客户端确认只收到部分输出", "amount_micros": -(provisional / 2)})
	if code != 200 || adj["reservation_state"] != ledger.StateReconciled {
		t.Fatalf("adjust: %d %v", code, adj)
	}
	if code, out, _ := c.call("root", "POST", "/reconciliation/"+itemID+"/adjust", map[string]any{"reason": "again", "amount_micros": -1}); code != 409 || errCode(out) != "conflict" {
		t.Fatalf("second adjust: %d %v", code, out)
	}
	if code, _, _ := c.call("olivia", "POST", "/reconciliation/missing/accept", map[string]any{"reason": "x"}); code != 404 {
		t.Fatalf("missing item: %d", code)
	}
	_, list, _ = c.call("olivia", "GET", "/reconciliation?reservation_id="+r2, nil)
	item2 := list["items"].([]any)[0].(map[string]any)["id"].(string)
	if code, out, _ := c.call("olivia", "POST", "/reconciliation/"+item2+"/accept", map[string]any{"reason": "临时结算合理"}); code != 200 || out["reservation_state"] != ledger.StateReconciled {
		t.Fatalf("accept: %d %v", code, out)
	}
	if rep, err := c.led.Verify(context.Background()); err != nil || !rep.OK() {
		t.Fatalf("ledger drift: %v %v", err, rep.Drifts)
	}
	// 审计：只有 ops / admin 可查；调整与接受都有记录。
	if code, _, _ := c.call("bob", "GET", "/audit", nil); code != 403 {
		t.Fatalf("manager audit: %d", code)
	}
	code, audit, _ := c.call("root", "GET", "/audit?object_type=reconciliation_item", nil)
	if code != 200 || len(audit["items"].([]any)) != 2 {
		t.Fatalf("audit: %d %v", code, audit)
	}
	code, page, _ := c.call("olivia", "GET", "/audit?limit=1", nil)
	if code != 200 || page["next_cursor"] == nil {
		t.Fatalf("audit pagination: %d %v", code, page)
	}
	if code, _, _ := c.call("olivia", "GET", "/audit?cursor=abc", nil); code != 400 {
		t.Fatalf("bad audit cursor: %d", code)
	}
}

func TestStrategyOverrideOnlyInDevMode(t *testing.T) {
	c := newCP(t)
	body := map[string]any{"kind": "new_key", "reason": "评测", "payload": map[string]any{"models": []string{"mockllm/cheap-mini"},
		"validity_days": 1, "purpose": "路由评测", "allow_strategy_override": true}}
	if code, out, _ := c.call("alice", "POST", "/approval-requests", body); code != 400 || errCode(out) != "invalid_request" {
		t.Fatalf("override outside dev mode: %d %v", code, out)
	}
	c.srv.d.Approvals = approval.New(c.st, c.led, approvalConfig(c.reg, true))
	code, req, _ := c.call("alice", "POST", "/approval-requests", body)
	if code != 201 {
		t.Fatalf("override in dev mode: %d %v", code, req)
	}
	if code, out, _ := c.call("erin", "POST", "/approval-requests/"+req["id"].(string)+"/approve", map[string]any{}); code != 200 {
		t.Fatalf("approve: %d %v", code, out)
	}
	var flag int
	var status string
	c.st.R.QueryRow(`SELECT allow_strategy_override, status FROM grants WHERE approval_request_id = ?`, req["id"]).Scan(&flag, &status)
	if flag != 1 || status != "active" {
		t.Fatalf("the evaluation key must carry the override flag: flag %d status %s", flag, status)
	}
}

func TestIdempotencyKeyStore(t *testing.T) {
	c := newCP(t)
	post := func(who, path, key string, body any) (int, map[string]any, http.Header) {
		t.Helper()
		data, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", APIPrefix+path, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+token(who))
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		c.srv.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out, rec.Header()
	}
	body := map[string]any{"kind": "quota_increase", "payload": map[string]any{"extra_micros_per_day": 1_000_000, "days": 1}, "reason": "幂等"}
	code1, a1, h1 := post("alice", "/approval-requests", "key-1", body)
	code2, a2, h2 := post("alice", "/approval-requests", "key-1", body)
	if code1 != 201 || code2 != 201 || a1["id"] != a2["id"] || h1.Get("Idempotent-Replayed") != "" || h2.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %d %v %v %v", code1, code2, a1["id"], a2["id"], h2)
	}
	var reqs int
	c.st.R.QueryRow(`SELECT count(*) FROM approval_requests`).Scan(&reqs)
	if reqs != 1 {
		t.Fatalf("a replayed submission must not create a second request: %d", reqs)
	}
	changed := map[string]any{"kind": "quota_increase", "payload": map[string]any{"extra_micros_per_day": 2_000_000, "days": 1}, "reason": "幂等"}
	if code, out, _ := post("alice", "/approval-requests", "key-1", changed); code != 422 || errCode(out) != "idempotency_key_reused" {
		t.Fatalf("same key, different body: %d %v", code, out)
	}
	if code, _, _ := post("amy", "/approval-requests", "key-1", body); code != 201 {
		t.Fatalf("keys are scoped per principal: %d", code)
	}
	if code, out, _ := post("alice", "/approval-requests", strings.Repeat("k", 200), body); code != 400 {
		t.Fatalf("overlong key: %d %v", code, out)
	}
	// 校验失败（4xx）也会被保存并重放。
	bad := map[string]any{"kind": "quota_increase", "payload": map[string]any{"extra_micros_per_day": 1, "days": 0}, "reason": "x"}
	c1, _, _ := post("alice", "/approval-requests", "key-bad", bad)
	c2, _, h := post("alice", "/approval-requests", "key-bad", bad)
	if c1 != 400 || c2 != 400 || h.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("4xx replay: %d %d %v", c1, c2, h)
	}
	// 查看 Key 不进入幂等存储。
	gid := c.defaultKey("alice")
	if code, _, _ := post("alice", "/grants/"+gid+"/reveal", "reveal-key", nil); code != 200 {
		t.Fatalf("reveal: %d", code)
	}
	var stored int
	c.st.R.QueryRow(`SELECT count(*) FROM idempotency_keys WHERE route LIKE '%/reveal'`).Scan(&stored)
	if stored != 0 {
		t.Fatal("reveal responses must never be stored")
	}
	// 同一个幂等键再次查看：实时读取（不是从存储重放），因为明文从不进入幂等存储。
	if code, _, h := post("alice", "/grants/"+gid+"/reveal", "reveal-key", nil); code != 200 || h.Get("Idempotent-Replayed") != "" {
		t.Fatalf("second reveal with the same key must be served live, not replayed: %d %v", code, h)
	}
}

// 请求 ctx 在处理中被取消（客户端断连）时，幂等行仍必须落为 done，同一 key 重试得到重放而不是永久 409。
func TestIdempotencyWriteBackSurvivesCancelledContext(t *testing.T) {
	c := newCP(t)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", APIPrefix+"/approval-requests", strings.NewReader(`{}`)).WithContext(ctx)
	p := store.Principal{ID: "alice"}
	c.srv.idempotent(httptest.NewRecorder(), req, p, "cancel-key", func(w http.ResponseWriter, r *http.Request, _ store.Principal) {
		cancel()
		w.WriteHeader(http.StatusOK)
	})
	var state string
	c.st.R.QueryRow(`SELECT state FROM idempotency_keys WHERE idem_key = 'cancel-key'`).Scan(&state)
	if state != "done" {
		t.Fatalf("idempotency row state = %q, want done", state)
	}
}
