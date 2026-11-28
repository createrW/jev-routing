package ledger

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/pricing"
	"jevrouting/internal/store"
)

var (
	cheapPrice  = pricing.Price{InputMicroUSDPerMTok: 100_000, OutputMicroUSDPerMTok: 400_000}
	stdPrice    = pricing.Price{InputMicroUSDPerMTok: 1_000_000, OutputMicroUSDPerMTok: 4_000_000}
	strongPrice = pricing.Price{InputMicroUSDPerMTok: 5_000_000, OutputMicroUSDPerMTok: 20_000_000}
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	l       *Ledger
	clock   *fakeClock
	grantID string
	account string
}

// newFixture 创建一个 active grant（g-1，申请人 alice），其预算账户上限为 limit。
func newFixture(t *testing.T, limit int64) *fixture {
	t.Helper()
	clock := &fakeClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jev.db"), store.Options{Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{t: t, ctx: context.Background(), st: st, l: New(st, clock.Now), clock: clock, grantID: "g-1", account: "grant:g-1"}
	if _, err := st.SyncDirectory(f.ctx, []store.Department{{ID: "platform"}}, nil, []store.Principal{
		{ID: "alice", Role: "employee", DepartmentID: "platform"},
		{ID: "bob", Role: "dept_head", DepartmentID: "platform"},
		{ID: "olivia", Role: "ai_admin"},
	}); err != nil {
		t.Fatal(err)
	}
	f.addGrant("g-1", "app-1", limit, PolicyDowngrade)
	return f
}

func (f *fixture) addGrant(grantID, appID string, limit int64, policy string) {
	f.t.Helper()
	now := store.Millis(f.clock.Now())
	exp := store.Millis(f.clock.Now().Add(24 * time.Hour))
	f.exec(`INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
		VALUES (?, 'alice', 'platform', '["mockllm/cheap-mini","mockllm/std-plus","mockllm/strong-pro"]', ?, 86400, ?, 'test', 'approved', ?, ?)`, appID, limit, policy, now, now)
	f.exec(`INSERT INTO grants (id, application_id, principal_id, department_id, models_json, budget_policy, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, created_at, updated_at)
		VALUES (?, ?, 'alice', 'platform', '["mockllm/cheap-mini","mockllm/std-plus","mockllm/strong-pro"]', ?, 'active', ?, ?, ?, 'sk-bf-xx', ?, ?, ?)`,
		grantID, appID, policy, exp, "jev-grant-"+grantID, "vk-"+grantID, "sha-"+grantID, now, now)
	f.exec(`INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at) VALUES (?, 'grant', ?, ?, ?, ?)`,
		"grant:"+grantID, grantID, limit, now, now)
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.st.W.Exec(q, args...); err != nil {
		f.t.Fatalf("exec %q: %v", q, err)
	}
}

func (f *fixture) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.st.R.QueryRow(q, args...).Scan(&n); err != nil {
		f.t.Fatalf("count %q: %v", q, err)
	}
	return n
}

func (f *fixture) balance() AccountBalance {
	f.t.Helper()
	var b AccountBalance
	var limit sql.NullInt64
	if err := f.st.R.QueryRow(`SELECT id, limit_micros, held_micros, settled_micros, excess_micros FROM budget_accounts WHERE id = ?`, f.account).
		Scan(&b.ID, &limit, &b.HeldMicros, &b.SettledMicros, &b.ExcessMicros); err != nil {
		f.t.Fatal(err)
	}
	if limit.Valid {
		b.LimitMicros = &limit.Int64
	}
	return b
}

func (f *fixture) state(resID string) string {
	f.t.Helper()
	var s string
	if err := f.st.R.QueryRow(`SELECT state FROM reservations WHERE id = ?`, resID).Scan(&s); err != nil {
		f.t.Fatalf("state %s: %v", resID, err)
	}
	return s
}

func chainOf(model string, price pricing.Price) []ChainAttempt {
	return []ChainAttempt{{Model: model, Price: price, MaxOutputTokens: 100}}
}

func cheapCand(w int64) Candidate {
	return Candidate{Model: "mockllm/cheap-mini", Tier: "cheap", Chain: chainOf("mockllm/cheap-mini", cheapPrice), ReserveMicros: w}
}

func strongCand(w int64) Candidate {
	return Candidate{Model: "mockllm/strong-pro", Tier: "strong", Chain: chainOf("mockllm/strong-pro", strongPrice), ReserveMicros: w}
}

func (f *fixture) admit(resID string, desired string, cands ...Candidate) (*Admission, error) {
	return f.l.Admit(f.ctx, AdmitRequest{
		ReservationID: resID, GrantID: f.grantID, Candidates: cands, DesiredTier: desired,
		PromptTokensEst: 100, MaxOutputTokens: 100, TailAllowanceTokens: 512,
	})
}

func (f *fixture) mustAdmit(resID string, cands ...Candidate) *Admission {
	f.t.Helper()
	a, err := f.admit(resID, cands[0].Tier, cands...)
	if err != nil {
		f.t.Fatalf("admit %s: %v", resID, err)
	}
	return a
}

func (f *fixture) register(resID string, no int, model string) {
	f.t.Helper()
	if err := f.l.RegisterAttempt(f.ctx, AttemptStart{ReservationID: resID, AttemptNo: no, Model: model}); err != nil {
		f.t.Fatalf("register %s/%d: %v", resID, no, err)
	}
}

func reported(no int, prompt, completion int64) AttemptEvidence {
	return AttemptEvidence{AttemptNo: no, UsageState: UsageReported, Outcome: "success", StatusCode: 200, PromptTokens: prompt, CompletionTokens: completion}
}

func (f *fixture) finalize(resID string, ev ...AttemptEvidence) *FinalizeResult {
	f.t.Helper()
	r, err := f.l.Finalize(f.ctx, FinalizeRequest{ReservationID: resID, Attempts: ev})
	if err != nil {
		f.t.Fatalf("finalize %s: %v", resID, err)
	}
	return r
}

func (f *fixture) verifyClean() {
	f.t.Helper()
	rep, err := f.l.Verify(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	if !rep.OK() {
		f.t.Fatalf("ledger drift: %v", rep.Drifts)
	}
}
