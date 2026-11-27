package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
	_, out := c.approve("bob", c.apply("alice", "mockllm/std-plus"))
	gid := grantOf(out)["id"].(string)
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

func TestResetReveal(t *testing.T) {
	c := newCP(t)
	_, out := c.approve("bob", c.apply("alice"))
	gid := grantOf(out)["id"].(string)
	_, first, _ := c.call("alice", "POST", "/grants/"+gid+"/reveal", nil)
	for _, who := range []string{"alice", "bob", "frank"} {
		if code, _, _ := c.call(who, "POST", "/grants/"+gid+"/reset-reveal", map[string]any{"reason": "x"}); code != 403 {
			t.Fatalf("%s reset: %d", who, code)
		}
	}
	if code, _, _ := c.call("olivia", "POST", "/grants/"+gid+"/reset-reveal", map[string]any{}); code != 400 {
		t.Fatalf("reset without reason: %d", code)
	}
	code, res, _ := c.call("olivia", "POST", "/grants/"+gid+"/reset-reveal", map[string]any{"reason": "员工丢失了 Key，已核实身份"})
	if code != 200 || res["changed"] != true || grantOf(res)["reveal_state"] != "unrevealed" {
		t.Fatalf("reset: %d %v", code, res)
	}
	code, second, _ := c.call("alice", "POST", "/grants/"+gid+"/reveal", nil)
	if code != 200 || second["key"] != first["key"] {
		t.Fatalf("reveal after reset: %d", code)
	}
	if code, res, _ := c.call("root", "POST", "/grants/"+gid+"/reset-reveal", map[string]any{"reason": "again"}); code != 200 || res["changed"] != true {
		t.Fatalf("second reset: %d %v", code, res)
	}
	if code, res, _ := c.call("root", "POST", "/grants/"+gid+"/reset-reveal", map[string]any{"reason": "noop"}); code != 200 || res["changed"] != false {
		t.Fatalf("reset of an unrevealed grant must be a no-op: %d %v", code, res)
	}
	c.call("olivia", "POST", "/grants/"+gid+"/revoke", map[string]any{"reason": "done"})
	if code, out, _ := c.call("olivia", "POST", "/grants/"+gid+"/reset-reveal", map[string]any{"reason": "x"}); code != 409 || errCode(out) != "grant_not_active" {
		t.Fatalf("reset of a revoked grant: %d %v", code, out)
	}
	var n int
	c.st.R.QueryRow(`SELECT count(*) FROM audit_log WHERE object_id = ? AND action = 'grant.reset_reveal'`, gid).Scan(&n)
	if n != 2 {
		t.Fatalf("reset audits = %d", n)
	}
}

func TestStrategyOverrideOnlyInDevMode(t *testing.T) {
	c := newCP(t)
	body := map[string]any{"models": []string{"mockllm/cheap-mini"}, "budget_micros": 1_000_000, "validity_seconds": 3600,
		"reason": "评测", "allow_strategy_override": true}
	if code, out, _ := c.call("alice", "POST", "/applications", body); code != 400 || errCode(out) != "invalid_request" {
		t.Fatalf("override outside dev mode: %d %v", code, out)
	}
	c.srv.d.DevMode = true
	code, app, _ := c.call("alice", "POST", "/applications", body)
	if code != 201 || app["allow_strategy_override"] != true {
		t.Fatalf("override in dev mode: %d %v", code, app)
	}
	_, out := c.approve("bob", app["id"].(string))
	if g := grantOf(out); g["allow_strategy_override"] != true || g["status"] != "active" {
		t.Fatalf("grant must carry the override flag: %v", g)
	}
	var flag int
	c.st.R.QueryRow(`SELECT allow_strategy_override FROM grants WHERE id = ?`, grantOf(out)["id"]).Scan(&flag)
	if flag != 1 {
		t.Fatal("grants.allow_strategy_override not set")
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
	body := map[string]any{"models": []string{"mockllm/cheap-mini"}, "budget_micros": 1_000_000, "validity_seconds": 3600, "reason": "幂等"}
	code1, a1, h1 := post("alice", "/applications", "key-1", body)
	code2, a2, h2 := post("alice", "/applications", "key-1", body)
	if code1 != 201 || code2 != 201 || a1["id"] != a2["id"] || h1.Get("Idempotent-Replayed") != "" || h2.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %d %v %v %v", code1, code2, a1["id"], a2["id"], h2)
	}
	var apps int
	c.st.R.QueryRow(`SELECT count(*) FROM applications`).Scan(&apps)
	if apps != 1 {
		t.Fatalf("a replayed submission must not create a second application: %d", apps)
	}
	changed := map[string]any{"models": []string{"mockllm/cheap-mini"}, "budget_micros": 2_000_000, "validity_seconds": 3600, "reason": "幂等"}
	if code, out, _ := post("alice", "/applications", "key-1", changed); code != 422 || errCode(out) != "idempotency_key_reused" {
		t.Fatalf("same key, different body: %d %v", code, out)
	}
	if code, _, _ := post("amy", "/applications", "key-1", body); code != 201 {
		t.Fatalf("keys are scoped per principal: %d", code)
	}
	if code, out, _ := post("alice", "/applications", strings.Repeat("k", 200), body); code != 400 {
		t.Fatalf("overlong key: %d %v", code, out)
	}
	// 校验失败（4xx）也会被保存并重放。
	bad := map[string]any{"models": []string{"mockllm/nope"}, "budget_micros": 1, "validity_seconds": 1, "reason": "x"}
	c1, _, _ := post("alice", "/applications", "key-bad", bad)
	c2, _, h := post("alice", "/applications", "key-bad", bad)
	if c1 != 400 || c2 != 400 || h.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("4xx replay: %d %d %v", c1, c2, h)
	}
	// 领取 Key 不进入幂等存储。
	_, out := c.approve("bob", a1["id"].(string))
	gid := grantOf(out)["id"].(string)
	if code, _, _ := post("alice", "/grants/"+gid+"/reveal", "reveal-key", nil); code != 200 {
		t.Fatalf("reveal: %d", code)
	}
	var stored int
	c.st.R.QueryRow(`SELECT count(*) FROM idempotency_keys WHERE route LIKE '%/reveal'`).Scan(&stored)
	if stored != 0 {
		t.Fatal("reveal responses must never be stored")
	}
	if code, _, _ := post("alice", "/grants/"+gid+"/reveal", "reveal-key", nil); code != 410 {
		t.Fatalf("second reveal with the same key must not replay the plaintext: %d", code)
	}
}

// 请求 ctx 在处理中被取消（客户端断连）时，幂等行仍必须落为 done，同一 key 重试得到重放而不是永久 409。
func TestIdempotencyWriteBackSurvivesCancelledContext(t *testing.T) {
	c := newCP(t)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", APIPrefix+"/applications", strings.NewReader(`{}`)).WithContext(ctx)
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
