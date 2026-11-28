package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/router"
)

const plainBody = `{"model":"auto","messages":[{"role":"user","content":"hello there"}]}`

// gateWith 运行 Gate（可带请求头），返回响应（准入时为 nil）与 jev_request_id。
func (u *unit) gateWith(key, body string, headers map[string]string) (*schemas.HTTPResponse, string) {
	u.t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, err := u.p.HTTPTransportPreHook(ctx, httpReq(key, body, headers))
	if err != nil {
		u.t.Fatalf("hook error: %v", err)
	}
	return resp, requestIDFromCtx(ctx)
}

func errorBody(t *testing.T, resp *schemas.HTTPResponse) map[string]any {
	t.Helper()
	var out struct {
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatalf("error body %s: %v", resp.Body, err)
	}
	return out.Error
}

func (u *unit) setQuota(base int64) {
	u.led = u.led.WithQuota(ledger.QuotaConfig{DailyBaseMicros: base, MaxExtraPerDayMicros: 1, Location: time.UTC})
	u.p.d.Ledger = u.led
}

// 当日额度耗尽：402 daily_quota_exhausted，响应带额度日期、上限、已用、冻结、剩余、所需与重置时刻；追踪记为拒绝。
func TestDailyQuotaExhaustedIsReported(t *testing.T) {
	u := newUnit(t, 0, false)
	u.setQuota(10)
	gid := u.grant("sk-bf-quota", "active", floorScope, 1_000_000_000, time.Hour)
	resp, _ := u.gateWith("sk-bf-quota", plainBody, nil)
	if resp == nil || resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("resp = %+v, want 402", resp)
	}
	e := errorBody(t, resp)
	today := time.Now().UTC().Format(time.DateOnly)
	if e["code"] != CodeDailyQuotaExhausted || e["quota_day"] != today || e["limit_micros"] != float64(10) || e["used_micros"] != float64(0) ||
		e["held_micros"] != float64(0) || e["remaining_micros"] != float64(10) {
		t.Fatalf("error = %v", e)
	}
	if req, _ := e["required_micros"].(float64); req <= 10 {
		t.Fatalf("required_micros = %v", e["required_micros"])
	}
	reset, err := time.Parse(time.RFC3339, e["reset_at"].(string))
	if err != nil || !reset.After(time.Now()) || reset.Sub(time.Now()) > 24*time.Hour {
		t.Fatalf("reset_at = %v (%v)", e["reset_at"], err)
	}
	if tr := u.lastTrace(gid); tr.Decision != "rejected" || tr.RejectCode != CodeDailyQuotaExhausted {
		t.Fatalf("trace = %+v", tr)
	}
	var n int
	u.st.R.QueryRow(`SELECT count(*) FROM reservations`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d reservations written by a quota rejection", n)
	}
}

func candidateReserves(t *testing.T, u *unit, gid string) map[string]int64 {
	t.Helper()
	var cand string
	if err := u.st.R.QueryRow(`SELECT candidates_json FROM request_traces WHERE grant_id = ? ORDER BY received_at DESC, rowid DESC LIMIT 1`, gid).Scan(&cand); err != nil {
		t.Fatal(err)
	}
	var c struct {
		Candidates []struct {
			Model         string `json:"model"`
			ReserveMicros int64  `json:"reserve_micros"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(cand), &c); err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, x := range c.Candidates {
		out[x.Model] = x.ReserveMicros
	}
	return out
}

// 当日额度只够便宜档：准入降到便宜档，追踪记录预算降档。
func TestDailyQuotaDowngradesToWhatFits(t *testing.T) {
	u := newUnit(t, 0, true)
	gid := u.grant("sk-bf-down", "active", floorScope, 1_000_000_000, time.Hour)
	if _, err := u.st.W.Exec(`UPDATE grants SET allow_strategy_override = 1 WHERE id = ?`, gid); err != nil {
		t.Fatal(err)
	}
	strong := map[string]string{HeaderStrategy: "fixed_strong"}
	// 探测：额度充足时三个档位的预留额，然后释放这次预留。
	if resp, id := u.gateWith("sk-bf-down", plainBody, strong); resp != nil {
		t.Fatalf("probe rejected: %s", resp.Body)
	} else {
		u.p.releaseAfterAdmission(id, "probe")
	}
	w := candidateReserves(t, u, gid)
	cheap, std := w["mockllm/cheap-mini"], w["mockllm/std-plus"]
	if cheap <= 0 || std <= cheap {
		t.Fatalf("reserves = %v", w)
	}
	if _, err := u.st.W.Exec(`UPDATE budget_accounts SET limit_micros = ? WHERE owner_kind = 'quota'`, cheap); err != nil {
		t.Fatal(err)
	}
	resp, id := u.gateWith("sk-bf-down", plainBody, strong)
	if resp != nil {
		t.Fatalf("downgrade request rejected: %s", resp.Body)
	}
	tr := u.lastTrace(gid)
	if tr.Target != "mockllm/cheap-mini" || !tr.BudgetDowngrade || tr.DesiredTier != "strong" {
		t.Fatalf("trace = %+v", tr)
	}
	u.p.releaseAfterAdmission(id, "test")
	u.verify()
}

// 部门预算不足：402 budget_insufficient，只说明部门预算不足，不带部门的上限、余额与冻结额。
func TestDepartmentBudgetRejectionHidesTheDepartmentNumbers(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-dept-hide", "active", floorScope, 1_000_000_000, time.Hour)
	limit := int64(5)
	if _, err := u.led.SyncDepartmentAccounts(u.ctx, map[string]*int64{"platform": &limit}); err != nil {
		t.Fatal(err)
	}
	resp, _ := u.gateWith("sk-bf-dept-hide", plainBody, nil)
	if resp == nil || resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("resp = %+v", resp)
	}
	e := errorBody(t, resp)
	if e["code"] != CodeBudgetInsufficient || e["scope"] != "department" {
		t.Fatalf("error = %v", e)
	}
	for _, k := range []string{"limit_micros", "remaining_micros", "held_micros", "account", "used_micros"} {
		if _, ok := e[k]; ok {
			t.Errorf("department rejection exposes %s: %v", k, e)
		}
	}
}

// countingClassifier 统计 Jev 调用次数。
type countingClassifier struct {
	inner jev.Classifier
	calls atomic.Int64
}

func (c *countingClassifier) Classify(ctx context.Context, in jev.Input) (*jev.Result, error) {
	c.calls.Add(1)
	return c.inner.Classify(ctx, in)
}

// 同一个 Key 已有 16 个在途请求时，第 17 个在调用 Jev 之前就被 429 拒绝（Jev 调用计数不增加），并带 Retry-After。
func TestPerKeyLimitRejectsBeforeCallingJev(t *testing.T) {
	u := newUnit(t, 0, false)
	cls := &countingClassifier{inner: jev.NewMock(4000)}
	cfg := config.Defaults()
	u.p.d.Router = router.New(cls, config.Router{StaticDefaultTier: "cheap"}, cfg.Jev)
	u.p.d.DefaultStrategy = router.StrategyJev
	u.p.d.MaxInFlightPerGrant = 16
	gid := u.grant("sk-bf-busy", "active", floorScope, 1_000_000_000, time.Hour)
	var ids []string
	for i := 0; i < 16; i++ {
		resp, id := u.gateWith("sk-bf-busy", plainBody, nil)
		if resp != nil {
			t.Fatalf("request %d rejected: %s", i, resp.Body)
		}
		ids = append(ids, id)
	}
	if got := cls.calls.Load(); got != 16 {
		t.Fatalf("jev calls = %d, want 16", got)
	}
	resp, _ := u.gateWith("sk-bf-busy", plainBody, nil)
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests || errorBody(t, resp)["code"] != CodeRateLimited || resp.Headers["Retry-After"] == "" {
		t.Fatalf("17th request: %+v", resp)
	}
	if got := cls.calls.Load(); got != 16 {
		t.Fatalf("the rejected request reached Jev: %d calls", got)
	}
	if n := u.p.mgr.InFlight(gid); n != 16 {
		t.Fatalf("in flight = %d, want 16", n)
	}
	for _, id := range ids {
		u.p.releaseAfterAdmission(id, "test")
	}
	if n := u.p.mgr.InFlight(gid); n != 0 {
		t.Fatalf("in flight after release = %d", n)
	}
	u.verify()
}

// 在途计数在结算、准入后释放与准入前拒绝之后都回到 0（并发，-race）。
func TestInFlightCountReturnsToZero(t *testing.T) {
	u := newUnit(t, 0, false)
	gid := u.grant("sk-bf-count", "active", floorScope, 1_000_000_000, time.Hour)
	const n = 24
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, id := u.gateWith("sk-bf-count", plainBody, nil)
			if resp != nil {
				t.Errorf("request %d rejected: %s", i, resp.Body)
				return
			}
			ids[i] = id
		}(i)
	}
	// 同时有准入前就被拒绝的请求（显式模型不在范围内）：名额必须归还。
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := strings.Replace(plainBody, `"auto"`, `"mockllm/not-a-model"`, 1)
			if resp, _ := u.gateWith("sk-bf-count", body, nil); resp == nil {
				t.Error("an unknown explicit model was admitted")
			}
		}()
	}
	wg.Wait()
	if got := u.p.mgr.InFlight(gid); got != n {
		t.Fatalf("in flight = %d, want %d", got, n)
	}
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			if i%2 == 0 {
				u.p.finalize(id, "test") // 结算（没有 attempt：释放）
			} else {
				u.p.releaseAfterAdmission(id, "test")
			}
		}(i, id)
	}
	wg.Wait()
	if got := u.p.mgr.InFlight(gid); got != 0 {
		t.Fatalf("in flight after settlement = %d", got)
	}
	if st := u.p.mgr.Stats(5); st.InFlight != 0 || len(st.TopKeys) != 0 {
		t.Fatalf("stats = %+v", st)
	}
	u.verify()
}

// 大段 response_format 原样转发并计费：预留估算必须把它算进去。
func TestReserveEstimateCountsPassthroughFields(t *testing.T) {
	u := newUnit(t, 0, false)
	gid := u.grant("sk-bf-est", "active", floorScope, 1_000_000_000, time.Hour)
	estimate := func(body string) int64 {
		resp, id := u.gateWith("sk-bf-est", body, nil)
		if resp != nil {
			t.Fatalf("rejected: %s", resp.Body)
		}
		u.p.releaseAfterAdmission(id, "test")
		var est int64
		u.st.R.QueryRow(`SELECT prompt_tokens_est FROM request_traces WHERE jev_request_id = ?`, id).Scan(&est)
		return est
	}
	base := estimate(plainBody)
	schema := fmt.Sprintf(`{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","description":%q}}}`, strings.Repeat("字段说明", 500))
	withSchema := strings.Replace(plainBody, `"messages"`, `"response_format":`+schema+`,"messages"`, 1)
	got := estimate(withSchema)
	if got-base < int64(len(schema))/2 {
		t.Fatalf("estimate grew by %d for a %d-byte response_format, want at least %d", got-base, len(schema), len(schema)/2)
	}
	_ = gid
}
