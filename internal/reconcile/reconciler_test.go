package reconcile

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/ledger"
	"jevrouting/internal/pricing"
	"jevrouting/internal/store"
)

var strongPrice = pricing.Price{InputMicroUSDPerMTok: 5_000_000, OutputMicroUSDPerMTok: 20_000_000}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type fakeLogs struct {
	mu    sync.Mutex
	rows  map[string][]bifrostadmin.LogRow // 键为 request_id 或 "parent:"+id
	calls int
}

func (f *fakeLogs) ListLogs(_ context.Context, q url.Values) ([]bifrostadmin.LogRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if id := q.Get("request_id"); id != "" {
		return f.rows[id], nil
	}
	return f.rows["parent:"+q.Get("parent_request_id")], nil
}

func (f *fakeLogs) add(key string, row bifrostadmin.LogRow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[key] = append(f.rows[key], row)
}

type env struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	led   *ledger.Ledger
	clock *clock
	logs  *fakeLogs
	r     *Reconciler
	alive map[string]bool
}

const grace = 10 * time.Minute

func newEnv(t *testing.T) *env {
	t.Helper()
	c := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jev.db"), store.Options{Now: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.SyncDirectory(context.Background(), []store.Department{{ID: "platform"}}, nil, []store.Principal{
		{ID: "alice", Role: "employee", DepartmentID: "platform"}}); err != nil {
		t.Fatal(err)
	}
	now := store.Millis(c.Now())
	for _, q := range []string{
		`INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
			VALUES ('app-1', 'alice', 'platform', '["mockllm/strong-pro"]', 1000000, 86400, 'downgrade', 'test', 'approved', 0, 0)`,
		`INSERT INTO grants (id, application_id, principal_id, department_id, models_json, budget_policy, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, created_at, updated_at)
			VALUES ('g-1', 'app-1', 'alice', 'platform', '["mockllm/strong-pro"]', 'downgrade', 'active', 9999999999999, 'jev-grant-g-1', 'vk-1', 'sk-bf-xx', 'sha', 0, 0)`,
		`INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at) VALUES ('grant:g-1', 'grant', 'g-1', 1000000, 0, 0)`,
	} {
		if _, err := st.W.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = now
	e := &env{t: t, ctx: context.Background(), st: st, led: ledger.New(st, c.Now), clock: c, logs: &fakeLogs{rows: map[string][]bifrostadmin.LogRow{}},
		alive: map[string]bool{}}
	e.r = New(st, e.led, e.logs, c.Now, Config{Grace: grace, SweepThreshold: 30 * time.Minute}, func(id string) bool { return e.alive[id] }, nil)
	return e
}

func (e *env) admit(id string) {
	e.t.Helper()
	c := ledger.Candidate{Model: "mockllm/strong-pro", Tier: "strong", ReserveMicros: 21000,
		Chain: []ledger.ChainAttempt{{Model: "mockllm/strong-pro", Price: strongPrice, MaxOutputTokens: 1000}}}
	if _, err := e.led.Admit(e.ctx, ledger.AdmitRequest{ReservationID: id, GrantID: "g-1", Candidates: []ledger.Candidate{c}, DesiredTier: "strong",
		PromptTokensEst: 100, MaxOutputTokens: 1000, TailAllowanceTokens: 512}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.W.Exec(`INSERT INTO request_traces (jev_request_id, grant_id, principal_id, department_id, received_at, endpoint, stream, decision)
		VALUES (?, 'g-1', 'alice', 'platform', ?, '/v1/chat/completions', 1, 'admitted')`, id, store.Millis(e.clock.Now())); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) register(id string) {
	e.t.Helper()
	if err := e.led.RegisterAttempt(e.ctx, ledger.AttemptStart{ReservationID: id, AttemptNo: 0, Model: "mockllm/strong-pro"}); err != nil {
		e.t.Fatal(err)
	}
}

// disconnected 模拟一个已交付 20 个 token 后断连的流式请求（usage_unknown）。
func (e *env) disconnected(id string) {
	e.t.Helper()
	e.admit(id)
	e.register(id)
	d := int64(20)
	if _, err := e.led.Finalize(e.ctx, ledger.FinalizeRequest{ReservationID: id, Attempts: []ledger.AttemptEvidence{{AttemptNo: 0,
		UsageState: ledger.UsageAmbiguous, Outcome: "client_disconnect", StatusCode: 499, DeliveredOutputTokensEst: &d}}}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) state(id string) (string, int64) {
	e.t.Helper()
	var s string
	var v int64
	if err := e.st.R.QueryRow(`SELECT state, settled_micros FROM reservations WHERE id = ?`, id).Scan(&s, &v); err != nil {
		e.t.Fatal(err)
	}
	return s, v
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.st.R.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) run() Report {
	e.t.Helper()
	rep, err := e.r.RunOnce(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return rep
}

func (e *env) verify() {
	e.t.Helper()
	rep, err := e.led.Verify(e.ctx)
	if err != nil || !rep.OK() {
		e.t.Fatalf("ledger drift: %v %v", err, rep.Drifts)
	}
}

func row(id string, mut func(*bifrostadmin.LogRow)) bifrostadmin.LogRow {
	vk := "vk-1"
	r := bifrostadmin.LogRow{ID: id, Provider: "mockllm", Model: "strong-pro", Status: "success", VirtualKeyID: &vk,
		Timestamp: time.Date(2026, 11, 27, 12, 0, 1, 0, time.UTC), Metadata: map[string]any{"jev_request_id": id},
		TokenUsage: &bifrostadmin.TokenUsage{PromptTokens: 80, CompletionTokens: 50}}
	if mut != nil {
		mut(&r)
	}
	return r
}

func TestNothingHappensWithinGrace(t *testing.T) {
	e := newEnv(t)
	e.disconnected("r1")
	e.clock.Add(grace - time.Second)
	rep := e.run()
	if s, _ := e.state("r1"); s != ledger.StateUsageUnknown || rep.Provisional != 0 || e.logs.calls != 0 {
		t.Fatalf("within grace: state %s rep %+v calls %d", s, rep, e.logs.calls)
	}
	e.verify()
}

func TestProvisionalAfterGraceWithoutEvidence(t *testing.T) { // AE9
	e := newEnv(t)
	e.disconnected("r1")
	e.clock.Add(grace + time.Second)
	rep := e.run()
	s, v := e.state("r1")
	if s != ledger.StateProvisional || v != 11140 || rep.Provisional != 1 {
		t.Fatalf("state %s settled %d rep %+v", s, v, rep)
	}
	if e.count(`SELECT count(*) FROM reconciliation_items WHERE reservation_id = 'r1' AND kind = 'usage_unknown' AND status = 'open'`) != 1 {
		t.Fatal("the item must stay open after provisional settlement")
	}
	var traceState string
	var traceCost int64
	e.st.R.QueryRow(`SELECT settlement_state, cost_micros FROM request_traces WHERE jev_request_id = 'r1'`).Scan(&traceState, &traceCost)
	if traceState != ledger.StateProvisional || traceCost != 11140 {
		t.Fatalf("trace not synced: %s %d", traceState, traceCost)
	}
	e.verify()
}

func TestMatchingSuccessLogSettlesActual(t *testing.T) {
	e := newEnv(t)
	e.disconnected("r1")
	e.logs.add("r1", row("r1", nil))
	e.clock.Add(grace + time.Second)
	rep := e.run()
	if s, v := e.state("r1"); s != ledger.StateSettled || v != 80*5+50*20 || rep.Resolved != 1 || rep.Provisional != 0 {
		t.Fatalf("state %s settled %d rep %+v", s, v, rep)
	}
	e.verify()
}

func TestMismatchedLogsAreIgnored(t *testing.T) {
	e := newEnv(t)
	e.disconnected("r1")
	other := "vk-other"
	for i, mut := range []func(*bifrostadmin.LogRow){
		func(r *bifrostadmin.LogRow) { r.VirtualKeyID = &other },
		func(r *bifrostadmin.LogRow) { r.Metadata = map[string]any{"jev_request_id": "someone-else"} },
		func(r *bifrostadmin.LogRow) { r.Model = "cheap-mini" },
		func(r *bifrostadmin.LogRow) { r.Timestamp = r.Timestamp.Add(-48 * time.Hour) },
	} {
		r := row("r1", mut)
		r.TokenUsage = &bifrostadmin.TokenUsage{PromptTokens: 1, CompletionTokens: 1}
		if i > 0 {
			r.ID = "r1" // 同一 request id 的多行（例如被伪造的行）
		}
		e.logs.add("r1", r)
	}
	// 匹配但不是成功行（断连行的 usage 可能是估算）：不当作 provider 回报的 usage。
	e.logs.add("r1", row("r1", func(r *bifrostadmin.LogRow) { r.Status = "error" }))
	e.clock.Add(grace + time.Second)
	e.run()
	if s, v := e.state("r1"); s != ledger.StateProvisional || v != 11140 {
		t.Fatalf("mismatched or non-success logs must not change the provisional charge: %s %d", s, v)
	}
	if n := e.count(`SELECT count(*) FROM reconciliation_items WHERE reservation_id = 'r1' AND kind = 'evidence_mismatch'`); n != 1 {
		// 所有伪造行共用同一个日志 id，因此只记录一次。
		t.Fatalf("evidence_mismatch items = %d", n)
	}
	e.run()
	if n := e.count(`SELECT count(*) FROM reconciliation_items WHERE kind = 'evidence_mismatch'`); n != 1 {
		t.Fatalf("repeated runs must not duplicate mismatch items: %d", n)
	}
	e.verify()
}

func TestLateUsageAfterProvisional(t *testing.T) {
	e := newEnv(t)
	e.disconnected("r1")
	e.clock.Add(grace + time.Second)
	e.run()
	e.logs.add("r1", row("r1", nil))
	rep := e.run()
	if s, v := e.state("r1"); s != ledger.StateReconciled || v != 1400 || rep.Resolved != 1 {
		t.Fatalf("late usage: %s %d %+v", s, v, rep)
	}
	var amount int64
	e.st.R.QueryRow(`SELECT amount_micros FROM ledger_entries WHERE kind = 'adjust' AND reason = 'late_usage'`).Scan(&amount)
	if amount != 1400-11140 {
		t.Fatalf("late_usage adjust = %d", amount)
	}
	e.verify()
}

func TestStartupSweepAndFollowUp(t *testing.T) {
	e := newEnv(t)
	e.admit("no-attempt")
	e.admit("crashed")
	e.register("crashed")
	rep, err := e.r.StartupSweep(e.ctx)
	if err != nil || rep.SweptReleased != 1 || rep.SweptUnknown != 1 {
		t.Fatalf("startup sweep: %+v %v", rep, err)
	}
	if s, _ := e.state("no-attempt"); s != ledger.StateReleased {
		t.Fatalf("no-attempt state %s", s)
	}
	var reason string
	e.st.R.QueryRow(`SELECT reason FROM reconciliation_items WHERE reservation_id = 'crashed'`).Scan(&reason)
	if s, _ := e.state("crashed"); s != ledger.StateUsageUnknown || reason != "crash_no_evidence" {
		t.Fatalf("crashed: %s %s", s, reason)
	}
	e.clock.Add(grace + time.Second)
	rep = e.run()
	if s, v := e.state("crashed"); s != ledger.StateProvisional || v != 21000 {
		t.Fatalf("crash without evidence must be provisionally charged the whole hold: %s %d", s, v)
	}
	if s, v := e.state("no-attempt"); s != ledger.StateReleased || v != 0 || rep.AcceptedReleases != 1 {
		t.Fatalf("no-attempt after recheck: %s %d %+v", s, v, rep)
	}
	if e.count(`SELECT count(*) FROM reconciliation_items WHERE reservation_id = 'no-attempt' AND status = 'open'`) != 0 {
		t.Fatal("recheck item should be resolved")
	}
	e.verify()
}

func TestSweptThenFoundIsCharged(t *testing.T) {
	e := newEnv(t)
	e.admit("r1")
	if _, err := e.r.StartupSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.logs.add("r1", row("r1", func(r *bifrostadmin.LogRow) {
		r.TokenUsage = &bifrostadmin.TokenUsage{PromptTokens: 100, CompletionTokens: 100}
	}))
	e.clock.Add(grace + time.Second)
	e.run()
	if s, v := e.state("r1"); s != ledger.StateReconciled || v != 2500 {
		t.Fatalf("released → found evidence: %s %d", s, v)
	}
	e.verify()
}

func TestPeriodicSweepRespectsThresholdAndHeartbeat(t *testing.T) {
	e := newEnv(t)
	e.admit("old-alive")
	e.admit("old-dead")
	e.clock.Add(31 * time.Minute)
	e.admit("recent")
	e.alive["old-alive"] = true
	rep := e.run()
	if rep.SweptReleased != 1 {
		t.Fatalf("rep %+v", rep)
	}
	for id, want := range map[string]string{"old-alive": ledger.StateHeld, "old-dead": ledger.StateReleased, "recent": ledger.StateHeld} {
		if s, _ := e.state(id); s != want {
			t.Fatalf("%s: %s, want %s", id, s, want)
		}
	}
	e.verify()
}

func TestCostMismatchOpensItemWithoutAdjusting(t *testing.T) {
	e := newEnv(t)
	for _, id := range []string{"ok", "bad"} {
		e.admit(id)
		e.register(id)
		if _, err := e.led.Finalize(e.ctx, ledger.FinalizeRequest{ReservationID: id, Attempts: []ledger.AttemptEvidence{{AttemptNo: 0,
			UsageState: ledger.UsageReported, Outcome: "success", StatusCode: 200, PromptTokens: 80, CompletionTokens: 50, BifrostLogID: id}}}); err != nil {
			t.Fatal(err)
		}
	}
	okCost, badCost := 0.0014, 0.0020 // 账本 1400 µ$
	e.logs.add("ok", row("ok", func(r *bifrostadmin.LogRow) { r.Cost = &okCost }))
	e.logs.add("bad", row("bad", func(r *bifrostadmin.LogRow) { r.Cost = &badCost }))
	e.clock.Add(time.Minute)
	rep := e.run()
	if rep.CostChecked != 2 || rep.CostMismatch != 1 {
		t.Fatalf("rep %+v", rep)
	}
	if n := e.count(`SELECT count(*) FROM reconciliation_items WHERE reservation_id = 'bad' AND kind = 'cost_mismatch' AND status = 'open'`); n != 1 {
		t.Fatalf("cost_mismatch items = %d", n)
	}
	if _, v := e.state("bad"); v != 1400 || e.count(`SELECT count(*) FROM ledger_entries WHERE kind = 'adjust'`) != 0 {
		t.Fatal("cost mismatches must never adjust automatically")
	}
	e.run()
	if n := e.count(`SELECT count(*) FROM reconciliation_items WHERE kind = 'cost_mismatch'`); n != 1 {
		t.Fatalf("repeated checks must not duplicate: %d", n)
	}
	e.verify()
}

func TestConcurrentReconcilersTakeEffectOnce(t *testing.T) { // AE6
	e := newEnv(t)
	for _, id := range []string{"r1", "r2", "r3"} {
		e.disconnected(id)
	}
	e.logs.add("r2", row("r2", nil))
	e.clock.Add(grace + time.Second)
	other := New(e.st, e.led, e.logs, e.clock.Now, Config{Grace: grace, SweepThreshold: 30 * time.Minute}, nil, nil)
	var wg sync.WaitGroup
	for _, rc := range []*Reconciler{e.r, other, e.r, other} {
		wg.Add(1)
		go func(rc *Reconciler) {
			defer wg.Done()
			if _, err := rc.RunOnce(e.ctx); err != nil {
				t.Errorf("run: %v", err)
			}
		}(rc)
	}
	wg.Wait()
	for id, want := range map[string]int64{"r1": 11140, "r2": 1400, "r3": 11140} {
		if _, v := e.state(id); v != want {
			t.Fatalf("%s settled %d, want %d", id, v, want)
		}
	}
	if n := e.count(`SELECT count(*) FROM ledger_entries WHERE kind = 'provisional' AND account_id LIKE 'grant:%'`); n != 2 {
		t.Fatalf("provisional entries = %d, want exactly 2", n)
	}
	e.verify()
}

// 已 provisional 的积压不得占满批次而饿死新的 usage_unknown。
func TestProvisionalBacklogDoesNotStarveNewUnknown(t *testing.T) {
	e := newEnv(t)
	e.r.cfg.BatchSize = 2
	e.disconnected("a1")
	e.disconnected("a2")
	e.clock.Add(grace + time.Second)
	e.run()
	e.disconnected("b1")
	e.clock.Add(grace + time.Second)
	e.run()
	if s, _ := e.state("b1"); s != ledger.StateProvisional {
		t.Fatalf("new usage_unknown starved behind provisional backlog: %s", s)
	}
	e.verify()
}

// 启动清扫必须跨批次处理全部 held 预留。
func TestStartupSweepCoversMoreThanOneBatch(t *testing.T) {
	e := newEnv(t)
	e.r.cfg.BatchSize = 2
	for _, id := range []string{"h1", "h2", "h3", "h4", "h5"} {
		e.admit(id)
	}
	rep, err := e.r.StartupSweep(e.ctx)
	if err != nil || rep.SweptReleased != 5 {
		t.Fatalf("startup sweep: %+v %v", rep, err)
	}
	if n := e.count(`SELECT count(*) FROM reservations WHERE state = 'held'`); n != 0 {
		t.Fatalf("%d held reservations left after startup sweep", n)
	}
}

// 经迟到 usage 补记的 attempt：成本检查游标已越过其预留的 finalized_at，仍须被比对，费用不符时打开 cost_mismatch。
func TestLateUsageAttemptIsCostChecked(t *testing.T) {
	e := newEnv(t)
	e.disconnected("r1")
	e.clock.Add(grace + time.Second)
	if rep := e.run(); rep.Provisional != 1 { // 临时结算时写入 r1 的 finalized_at
		t.Fatalf("provisional round: %+v", rep)
	}
	e.clock.Add(time.Second)
	finalizeReported(t, e, "later") // finalized_at 晚于 r1；本轮成本检查后游标越过 r1
	okCost := 0.0014
	e.logs.add("later", row("later", func(r *bifrostadmin.LogRow) { r.Cost = &okCost }))
	e.clock.Add(time.Minute)
	if rep := e.run(); rep.CostChecked != 1 {
		t.Fatalf("cost-check round: %+v", rep)
	}
	badCost := 0.0020 // 账本按注册表单价计 1400 µ$
	e.logs.add("r1", row("r1", func(r *bifrostadmin.LogRow) { r.Cost = &badCost }))
	e.clock.Add(time.Minute)
	rep := e.run()
	if rep.Resolved != 1 {
		t.Fatalf("late usage not resolved: %+v", rep)
	}
	if n := e.count(`SELECT count(*) FROM reconciliation_items WHERE reservation_id = 'r1' AND kind = 'cost_mismatch' AND status = 'open'`); n != 1 {
		t.Fatalf("late-usage attempt was not cost-checked: cost_mismatch items = %d (rep %+v)", n, rep)
	}
	e.verify()
}

func finalizeReported(t *testing.T, e *env, id string) {
	t.Helper()
	e.admit(id)
	e.register(id)
	if _, err := e.led.Finalize(e.ctx, ledger.FinalizeRequest{ReservationID: id, Attempts: []ledger.AttemptEvidence{{AttemptNo: 0,
		UsageState: ledger.UsageReported, Outcome: "success", StatusCode: 200, PromptTokens: 80, CompletionTokens: 50, BifrostLogID: id}}}); err != nil {
		t.Fatal(err)
	}
}

// 日志尚未落盘时不得让 attempt 永久退出成本检查。
func TestCostCheckRetriesWhenLogNotYetVisible(t *testing.T) {
	e := newEnv(t)
	finalizeReported(t, e, "late")
	e.clock.Add(time.Minute)
	if rep := e.run(); rep.CostChecked != 0 {
		t.Fatalf("rep %+v", rep)
	}
	badCost := 0.0020
	e.logs.add("late", row("late", func(r *bifrostadmin.LogRow) { r.Cost = &badCost }))
	e.clock.Add(time.Minute)
	rep := e.run()
	if rep.CostChecked != 1 || rep.CostMismatch != 1 {
		t.Fatalf("late log never checked: %+v", rep)
	}
}

// 批次边界上同一毫秒的 attempt 不得被水位线跳过。
func TestCostCheckSameMillisecondAcrossBatchBoundary(t *testing.T) {
	e := newEnv(t)
	e.r.cfg.BatchSize = 1
	okCost := 0.0014
	for _, id := range []string{"c1", "c2", "c3"} {
		finalizeReported(t, e, id)
		e.logs.add(id, row(id, func(r *bifrostadmin.LogRow) { r.Cost = &okCost }))
	}
	e.clock.Add(time.Minute)
	total := 0
	for i := 0; i < 4; i++ {
		total += e.run().CostChecked
	}
	if total != 3 {
		t.Fatalf("cost checked %d, want 3", total)
	}
}

// 一轮对账正在运行时，手动触发立即返回“正在运行”，不阻塞（KTD15）。
func TestManualRunDoesNotWaitForARunningOne(t *testing.T) {
	e := newEnv(t)
	e.r.mu.Lock()
	start := time.Now()
	if _, err := e.r.TryRunOnce(context.Background()); !errors.Is(err, ErrRunning) {
		t.Fatalf("err = %v, want ErrRunning", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("TryRunOnce blocked")
	}
	e.r.mu.Unlock()
	if _, err := e.r.TryRunOnce(context.Background()); err != nil {
		t.Fatalf("run after the lock is released: %v", err)
	}
	if last := e.r.Last(); last.At.IsZero() || last.Error != "" {
		t.Fatalf("last run = %+v", last)
	}
}

// 首批 held 全是活跃长流时，周期 sweep 仍必须向后翻页清扫后面的孤儿 held 预留。
func TestSweepSkipsActiveStreamAndStillSweepsLaterHeld(t *testing.T) {
	e := newEnv(t)
	e.r.cfg.BatchSize = 2
	e.admit("a1")
	e.admit("a2")
	e.alive["a1"] = true
	e.alive["a2"] = true
	e.clock.Add(time.Second)
	e.admit("orphan")
	e.clock.Add(e.r.cfg.SweepThreshold + time.Second)
	rep := e.run()
	if rep.SweptReleased != 1 {
		t.Fatalf("expected orphan held reservation to be swept past active batch, got %+v", rep)
	}
	if s, _ := e.state("orphan"); s != ledger.StateReleased {
		t.Fatalf("orphan state = %s, want released", s)
	}
	if s, _ := e.state("a1"); s != ledger.StateHeld {
		t.Fatalf("active a1 must remain held, got %s", s)
	}
}

// 超出一批的 provisional 积压通过轮转公平推进，后面的项不会永久饿死。
func TestProvisionalBacklogRotatesWithoutStarvingLaterItems(t *testing.T) {
	e := newEnv(t)
	e.r.cfg.BatchSize = 2
	for _, id := range []string{"p1", "p2", "p3"} {
		e.disconnected(id)
	}
	e.clock.Add(grace + time.Second)
	// 第一轮处理 p1, p2 -> provisional；第二轮处理新的 p3 -> provisional。
	e.run()
	e.run()
	// 此时三项均在 provisional，且均未到日志。只给 p3 补上日志。
	e.logs.add("p3", row("p3", nil))
	// 最多两轮轮转，BatchSize=2 下 p3 一定能被轮到并结算！
	resolved := 0
	for i := 0; i < 2; i++ {
		e.clock.Add(time.Second)
		resolved += e.run().Resolved
	}
	if resolved != 1 {
		t.Fatalf("expected p3 in provisional backlog to rotate and resolve, got resolved=%d", resolved)
	}
	if s, _ := e.state("p3"); s != ledger.StateReconciled {
		t.Fatalf("p3 state = %s, want reconciled", s)
	}
}

// syncTrace 对 usage_unknown 与未定价（pricing_known=0）临时结算必须保留 cost_micros=NULL 与 cost_unknown=1，绝不覆写为 $0。
func TestSyncTracePreservesUnknownCostForUnpricedAndUnknownUsage(t *testing.T) {
	e := newEnv(t)

	// 1. e.admit("u1") 会创建 reservations 与 request_traces；登记一个 unpriced attempt（pricing_known=0）并推进清扫进入 usage_unknown
	e.admit("u1")
	e.register("u1")
	if _, err := e.st.W.ExecContext(e.ctx, `UPDATE attempts SET pricing_known = 0 WHERE reservation_id = 'u1' AND attempt_no = 0`); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(e.r.cfg.SweepThreshold + time.Second)
	e.run()

	var state string
	var cost sql.NullInt64
	var costUnknown int
	if err := e.st.R.QueryRowContext(e.ctx, `SELECT settlement_state, cost_micros, cost_unknown FROM request_traces WHERE jev_request_id = 'u1'`).
		Scan(&state, &cost, &costUnknown); err != nil {
		t.Fatal(err)
	}
	if state != ledger.StateUsageUnknown || cost.Valid || costUnknown != 1 {
		t.Fatalf("after sweep: state=%s cost=%+v cost_unknown=%d, want usage_unknown/NULL/1", state, cost, costUnknown)
	}

	// 2. 模拟未定价已汇报 attempt 经 provisional 临时结算（settled_micros=0），验证 syncTrace 仍保留 NULL 与 cost_unknown=1
	e.admit("u2")
	e.register("u2")
	if err := e.r.st.WriteTx(e.ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(e.ctx, `UPDATE attempts SET usage_state = 'reported', pricing_known = 0, prompt_tokens = 10, completion_tokens = 5 WHERE reservation_id = 'u2'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(e.ctx, `UPDATE reservations SET state = 'provisional', settled_micros = 0 WHERE id = 'u2'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.r.syncTrace(e.ctx, "u2")
	if err := e.st.R.QueryRowContext(e.ctx, `SELECT settlement_state, cost_micros, cost_unknown FROM request_traces WHERE jev_request_id = 'u2'`).
		Scan(&state, &cost, &costUnknown); err != nil {
		t.Fatal(err)
	}
	if state != ledger.StateProvisional || cost.Valid || costUnknown != 1 {
		t.Fatalf("after unpriced provisional sync: state=%s cost=%+v cost_unknown=%d, want provisional/NULL/1", state, cost, costUnknown)
	}
}
