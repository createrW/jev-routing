package ledger

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"jevrouting/internal/pricing"
	"jevrouting/internal/store"
)

func TestAdmitPicksFirstFittingCandidateAndMarksDowngrade(t *testing.T) {
	f := newFixture(t, 3000)
	a, err := f.admit("r1", "strong", strongCand(5000), cheapCand(1000))
	if err != nil {
		t.Fatal(err)
	}
	if a.ChosenIndex != 1 || a.Chosen.Model != "mockllm/cheap-mini" || !a.Downgraded {
		t.Fatalf("admission = %+v, want cheap chosen and marked downgraded", a)
	}
	if b := f.balance(); b.HeldMicros != 1000 || b.SettledMicros != 0 {
		t.Fatalf("balance = %+v", b)
	}
	if f.state("r1") != StateHeld {
		t.Fatalf("state = %s", f.state("r1"))
	}
	f.verifyClean()
}

func TestRejectPolicyOnlyTriesDesiredTier(t *testing.T) {
	f := newFixture(t, 3000)
	f.exec(`UPDATE grants SET budget_policy = 'reject' WHERE id = 'g-1'`)
	_, err := f.admit("r1", "strong", strongCand(5000), cheapCand(1000))
	be, ok := IsBudgetInsufficient(err)
	if !ok || be.RequiredMicros != 5000 {
		t.Fatalf("err = %v, want budget insufficient requiring 5000", err)
	}
	if n := f.count(`SELECT count(*) FROM reservations`); n != 0 {
		t.Fatalf("%d reservations written", n)
	}
}

func TestNoCandidateFitsReturnsDetailsAndWritesNothing(t *testing.T) {
	f := newFixture(t, 500)
	_, err := f.admit("r1", "cheap", cheapCand(1000))
	be, ok := IsBudgetInsufficient(err)
	if !ok {
		t.Fatalf("err = %v, want budget insufficient", err)
	}
	if be.AccountID != f.account || be.RemainingMicros != 500 || be.HeldMicros != 0 || be.RequiredMicros != 1000 || be.LimitMicros != 500 {
		t.Fatalf("details = %+v", be)
	}
	if f.count(`SELECT count(*) FROM reservations`) != 0 || f.count(`SELECT count(*) FROM ledger_entries`) != 0 {
		t.Fatal("rejected admission wrote rows")
	}
	if b := f.balance(); b.HeldMicros != 0 {
		t.Fatalf("balance changed: %+v", b)
	}
}

func TestAdmissionRechecksGrantInsideTransaction(t *testing.T) {
	f := newFixture(t, 10_000)
	// 预检查之后、准入之前被撤销：准入事务内重查，返回 key_revoked 且不写 reservation。
	f.exec(`UPDATE grants SET status = 'revoked' WHERE id = 'g-1'`)
	if _, err := f.admit("r1", "cheap", cheapCand(100)); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("err = %v, want ErrKeyRevoked", err)
	}
	if f.count(`SELECT count(*) FROM reservations`) != 0 {
		t.Fatal("revoked grant got a reservation")
	}

	g := newFixture(t, 10_000)
	g.clock.Advance(25 * time.Hour) // 过期判断使用注入的账本时钟
	if _, err := g.admit("r1", "cheap", cheapCand(100)); !errors.Is(err, ErrKeyExpired) {
		t.Fatalf("err = %v, want ErrKeyExpired", err)
	}

	h := newFixture(t, 10_000)
	h.exec(`UPDATE grants SET status = 'issuing', vk_id = NULL, key_sha256 = NULL WHERE id = 'g-1'`)
	if _, err := h.admit("r1", "cheap", cheapCand(100)); !errors.Is(err, ErrGrantNotActive) {
		t.Fatalf("err = %v, want ErrGrantNotActive", err)
	}
	if _, err := h.l.Admit(h.ctx, AdmitRequest{ReservationID: "r2", GrantID: "nope", Candidates: []Candidate{cheapCand(100)}, PromptTokensEst: 100, TailAllowanceTokens: 512}); !errors.Is(err, ErrGrantNotFound) {
		t.Fatalf("err = %v, want ErrGrantNotFound", err)
	}
}

func TestDuplicateReservationIDIsRejected(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(100))
	if _, err := f.admit("r1", "cheap", cheapCand(100)); !errors.Is(err, ErrReservationExists) {
		t.Fatalf("err = %v, want ErrReservationExists", err)
	}
	if b := f.balance(); b.HeldMicros != 100 {
		t.Fatalf("duplicate admission changed held: %+v", b)
	}
}

func TestFinalizeTwiceHasNoExtraEffect(t *testing.T) { // AE6
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(1000))
	f.register("r1", 0, "mockllm/cheap-mini")
	r := f.finalize("r1", reported(0, 100, 50))
	want := pricing.ActualMicros(cheapPrice, 100, 50) // 30
	if r.State != StateSettled || r.SettledMicros != want || r.AlreadyFinal {
		t.Fatalf("first finalize = %+v, want settled %d", r, want)
	}
	b1 := f.balance()
	entries := f.count(`SELECT count(*) FROM ledger_entries`)
	r2 := f.finalize("r1", reported(0, 100, 50))
	if !r2.AlreadyFinal || r2.State != StateSettled {
		t.Fatalf("second finalize = %+v, want AlreadyFinal", r2)
	}
	if b2 := f.balance(); !sameBalance(b1, b2) || f.count(`SELECT count(*) FROM ledger_entries`) != entries {
		t.Fatalf("second finalize had side effects: %+v -> %+v", b1, b2)
	}
	if b1.HeldMicros != 0 || b1.SettledMicros != want {
		t.Fatalf("balance = %+v", b1)
	}
	f.verifyClean()
}

func TestMixedChainSettlesSumOfReportedAttempts(t *testing.T) {
	f := newFixture(t, 10_000)
	c := Candidate{Model: "mockllm/std-plus", Tier: "std", ReserveMicros: 2000, Chain: []ChainAttempt{
		{Model: "mockllm/std-plus", Price: stdPrice, MaxOutputTokens: 100},
		{Model: "mockllm/cheap-mini", Price: cheapPrice, MaxOutputTokens: 100},
	}}
	f.mustAdmit("r1", c)
	f.register("r1", 0, "mockllm/std-plus")
	f.register("r1", 1, "mockllm/cheap-mini")
	failed := AttemptEvidence{AttemptNo: 0, UsageState: UsageReported, Outcome: "provider_error", StatusCode: 500, PromptTokens: 100}
	r := f.finalize("r1", failed, reported(1, 100, 50))
	want0 := pricing.ActualMicros(stdPrice, 100, 0)
	want1 := pricing.ActualMicros(cheapPrice, 100, 50)
	if r.State != StateSettled || r.SettledMicros != want0+want1 {
		t.Fatalf("finalize = %+v, want settled %d", r, want0+want1)
	}
	var k0, k1 int64
	if err := f.st.R.QueryRow(`SELECT amount_micros FROM ledger_entries WHERE idem_key = 'res:r1:a0:settle:grant:g-1'`).Scan(&k0); err != nil {
		t.Fatal(err)
	}
	if err := f.st.R.QueryRow(`SELECT amount_micros FROM ledger_entries WHERE idem_key = 'res:r1:a1:settle:grant:g-1'`).Scan(&k1); err != nil {
		t.Fatal(err)
	}
	if k0 != want0 || k1 != want1 {
		t.Fatalf("per-attempt entries = %d,%d want %d,%d", k0, k1, want0, want1)
	}
	f.verifyClean()
}

func TestAllNoneDefinitiveReleasesFully(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(1000))
	f.register("r1", 0, "mockllm/cheap-mini")
	r := f.finalize("r1", AttemptEvidence{AttemptNo: 0, UsageState: UsageNoneDefinitive, Outcome: "provider_error", StatusCode: 500})
	if r.State != StateReleased || r.SettledMicros != 0 {
		t.Fatalf("finalize = %+v", r)
	}
	if b := f.balance(); b.HeldMicros != 0 || b.SettledMicros != 0 {
		t.Fatalf("balance = %+v", b)
	}
	if f.count(`SELECT count(*) FROM reconciliation_items`) != 0 {
		t.Fatal("release must not open reconciliation items")
	}
	f.verifyClean()
}

func TestAbortBeforeDispatchReleasesFully(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(1000))
	if r := f.finalize("r1"); r.State != StateReleased {
		t.Fatalf("finalize without attempts = %+v, want released", r)
	}
	if b := f.balance(); b.HeldMicros != 0 {
		t.Fatalf("balance = %+v", b)
	}
	f.verifyClean()
}

func TestActualBelowReserveReleasesRemainderAndOverrunBlocksLaterAdmission(t *testing.T) {
	f := newFixture(t, 1000)
	f.mustAdmit("low", cheapCand(1000))
	f.register("low", 0, "mockllm/cheap-mini")
	if r := f.finalize("low", reported(0, 100, 50)); r.SettledMicros != 30 || r.OverrunMicros != 0 {
		t.Fatalf("below reserve = %+v", r)
	}
	if b := f.balance(); b.HeldMicros != 0 || b.SettledMicros != 30 {
		t.Fatalf("balance = %+v", b)
	}

	// 预留 50（链的最坏成本），实际 500：超出部分照实入账并计入 excess。
	f.mustAdmit("over", cheapCand(50))
	f.register("over", 0, "mockllm/cheap-mini")
	r := f.finalize("over", reported(0, 1000, 1000))
	actual := pricing.ActualMicros(cheapPrice, 1000, 1000) // 500
	if r.SettledMicros != actual || r.OverrunMicros != actual-50 {
		t.Fatalf("overrun finalize = %+v, want settled %d overrun %d", r, actual, actual-50)
	}
	b := f.balance()
	if b.SettledMicros != 30+actual || b.ExcessMicros != actual-50 || b.HeldMicros != 0 {
		t.Fatalf("balance after overrun = %+v", b)
	}
	// 准入看真实余量：limit 1000 − settled 530 = 470。
	if _, err := f.admit("next", "cheap", cheapCand(471)); err == nil {
		t.Fatal("admission beyond the real remaining budget must be refused after an overrun")
	}
	if _, err := f.admit("fits", "cheap", cheapCand(470)); err != nil {
		t.Fatalf("admission within the real remaining budget: %v", err)
	}
	f.verifyClean()
}

func TestSettlementUsesAdmissionPriceSnapshot(t *testing.T) {
	f := newFixture(t, 10_000)
	snap := pricing.Price{InputMicroUSDPerMTok: 300_000, OutputMicroUSDPerMTok: 900_000}
	f.mustAdmit("r1", Candidate{Model: "mockllm/cheap-mini", Tier: "cheap", ReserveMicros: 1000, Chain: chainOf("mockllm/cheap-mini", snap)})
	var route string
	f.st.R.QueryRow(`SELECT route_json FROM reservations WHERE id = 'r1'`).Scan(&route)
	if !strings.Contains(route, `"input_micro_usd_per_mtok":300000`) {
		t.Fatalf("route_json does not carry the price snapshot: %s", route)
	}
	f.register("r1", 0, "mockllm/cheap-mini")
	if r := f.finalize("r1", reported(0, 1000, 1000)); r.SettledMicros != pricing.ActualMicros(snap, 1000, 1000) {
		t.Fatalf("settled %d, want snapshot price %d", r.SettledMicros, pricing.ActualMicros(snap, 1000, 1000))
	}
}

func TestAmbiguousAttemptKeepsHoldAndOpensReconciliation(t *testing.T) {
	f := newFixture(t, 10_000)
	c := Candidate{Model: "mockllm/std-plus", Tier: "std", ReserveMicros: 2000, Chain: []ChainAttempt{
		{Model: "mockllm/std-plus", Price: stdPrice, MaxOutputTokens: 100},
		{Model: "mockllm/cheap-mini", Price: cheapPrice, MaxOutputTokens: 100},
	}}
	f.mustAdmit("r1", c)
	f.register("r1", 0, "mockllm/std-plus")
	f.register("r1", 1, "mockllm/cheap-mini")
	delivered := int64(6)
	r := f.finalize("r1",
		AttemptEvidence{AttemptNo: 0, UsageState: UsageReported, Outcome: "provider_error", StatusCode: 500, PromptTokens: 100},
		AttemptEvidence{AttemptNo: 1, UsageState: UsageAmbiguous, Outcome: "client_disconnect", StatusCode: 499, DeliveredOutputTokensEst: &delivered})
	if r.State != StateUsageUnknown || r.SettledMicros != 0 || len(r.ReconciliationItems) != 1 {
		t.Fatalf("finalize = %+v, want usage_unknown with one reconciliation item and no partial settlement", r)
	}
	if b := f.balance(); b.HeldMicros != 2000 || b.SettledMicros != 0 {
		t.Fatalf("whole reservation must stay frozen: %+v", b)
	}
	var cost sql.NullInt64
	f.st.R.QueryRow(`SELECT cost_micros FROM attempts WHERE reservation_id = 'r1' AND attempt_no = 0`).Scan(&cost)
	if !cost.Valid || cost.Int64 != pricing.ActualMicros(stdPrice, 100, 0) {
		t.Fatalf("reported attempt cost not recorded on the attempt row: %v", cost)
	}
	var kind, reason, status string
	f.st.R.QueryRow(`SELECT kind, reason, status FROM reconciliation_items WHERE id = ?`, r.ReconciliationItems[0]).Scan(&kind, &reason, &status)
	if kind != "usage_unknown" || reason != "client_disconnect" || status != "open" {
		t.Fatalf("reconciliation item = %s/%s/%s", kind, reason, status)
	}
	// 重复 Finalize 不再打开新的对账项。
	if r2 := f.finalize("r1"); !r2.AlreadyFinal || f.count(`SELECT count(*) FROM reconciliation_items`) != 1 {
		t.Fatalf("repeat finalize = %+v", r2)
	}
	f.verifyClean()
}

func TestRegisteredAttemptWithoutEvidenceIsAmbiguous(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(1000))
	f.register("r1", 0, "mockllm/cheap-mini")
	r := f.finalize("r1")
	if r.State != StateUsageUnknown {
		t.Fatalf("dispatched attempt without evidence = %+v, want usage_unknown", r)
	}
	var reason string
	f.st.R.QueryRow(`SELECT reason FROM reconciliation_items`).Scan(&reason)
	if reason != "missing_evidence" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestRegisterAttemptRules(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(1000))
	if err := f.l.RegisterAttempt(f.ctx, AttemptStart{ReservationID: "r1", AttemptNo: 0, Model: "mockllm/strong-pro"}); !errors.Is(err, ErrModelNotApproved) {
		t.Fatalf("model outside chain: err = %v", err)
	}
	f.register("r1", 0, "mockllm/cheap-mini")
	f.register("r1", 0, "mockllm/cheap-mini") // 幂等
	if err := f.l.RegisterAttempt(f.ctx, AttemptStart{ReservationID: "r1", AttemptNo: 0, Model: "mockllm/std-plus"}); !errors.Is(err, ErrAttemptConflict) && !errors.Is(err, ErrModelNotApproved) {
		t.Fatalf("conflicting re-registration: err = %v", err)
	}
	if err := f.l.RegisterAttempt(f.ctx, AttemptStart{ReservationID: "nope", AttemptNo: 0, Model: "mockllm/cheap-mini"}); !errors.Is(err, ErrReservationNotFound) {
		t.Fatalf("unknown reservation: err = %v", err)
	}
	f.finalize("r1", reported(0, 10, 10))
	if err := f.l.RegisterAttempt(f.ctx, AttemptStart{ReservationID: "r1", AttemptNo: 1, Model: "mockllm/cheap-mini"}); !errors.Is(err, ErrReservationFinal) {
		t.Fatalf("attempt after finalize: err = %v", err)
	}
	var dispatched int64
	f.st.R.QueryRow(`SELECT dispatched_at FROM attempts WHERE reservation_id = 'r1' AND attempt_no = 0`).Scan(&dispatched)
	if dispatched != store.Millis(f.clock.Now()) {
		t.Fatalf("dispatched_at = %d", dispatched)
	}
}

func TestCreateGrantAccount(t *testing.T) {
	f := newFixture(t, 10_000)
	f.addGrant("g-2", "app-2", 1, PolicyDowngrade) // 先建一个占位账户，再验证重复创建被拒绝
	limit := int64(5000)
	err := f.st.WriteTx(f.ctx, func(tx *sql.Tx) error { return CreateGrantAccount(f.ctx, tx, "g-2", &limit, 0) })
	if err == nil {
		t.Fatal("duplicate grant account must be rejected")
	}
	f.exec(`INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
		VALUES ('app-3', 'alice', 'platform', '[]', 1, 1, 'downgrade', 'r', 'approved', 0, 0)`)
	if err := f.st.WriteTx(f.ctx, func(tx *sql.Tx) error { return CreateGrantAccount(f.ctx, tx, "g-3", &limit, 0) }); err != nil {
		t.Fatal(err)
	}
	b, err := f.l.Balance(f.ctx, "grant:g-3")
	if err != nil || b.LimitMicros == nil || *b.LimitMicros != 5000 || b.HeldMicros != 0 {
		t.Fatalf("balance = %+v err %v", b, err)
	}
	// 不设上限的授权账户（v0.3 的默认 Key 与申请所得的 Key，KTD5）。
	if err := f.st.WriteTx(f.ctx, func(tx *sql.Tx) error { return CreateGrantAccount(f.ctx, tx, "g-4", nil, 0) }); err != nil {
		t.Fatal(err)
	}
	if b, err := f.l.Balance(f.ctx, "grant:g-4"); err != nil || b.LimitMicros != nil {
		t.Fatalf("unlimited balance = %+v err %v", b, err)
	}
}

func TestVerifyDetectsTamperedBalance(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(1000))
	f.verifyClean()
	f.exec(`UPDATE budget_accounts SET held_micros = held_micros + 1 WHERE id = 'grant:g-1'`)
	rep, err := f.l.Verify(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() {
		t.Fatal("tampered held balance not detected")
	}
}

// sameBalance 按值比较余额（LimitMicros 是指针）。
func sameBalance(a, b AccountBalance) bool {
	la, lb := int64(-1), int64(-1)
	if a.LimitMicros != nil {
		la = *a.LimitMicros
	}
	if b.LimitMicros != nil {
		lb = *b.LimitMicros
	}
	return a.ID == b.ID && la == lb && a.HeldMicros == b.HeldMicros && a.SettledMicros == b.SettledMicros && a.ExcessMicros == b.ExcessMicros
}

func TestInvalidEvidenceIsRejectedWithoutWritesAndFallbackFreezes(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(1000))
	f.register("r1", 0, "mockllm/cheap-mini")
	bad := [][]AttemptEvidence{
		{{AttemptNo: 0, UsageState: UsageAmbiguous, Outcome: "client_disconnect"}, reported(0, 10, 10)}, // 同一 attempt 两条证据
		{reported(0, -1, 10)},
		{{AttemptNo: 0, UsageState: UsageReported, PromptTokens: 10, CompletionTokens: 10, DeliveredOutputTokensEst: ptr(-3)}},
		{{AttemptNo: 0, UsageState: "pending"}},
		{{AttemptNo: 0, UsageState: "bogus"}},
		{reported(0, MaxTokensPerAttempt+1, 0)},
	}
	for i, ev := range bad {
		if _, err := f.l.Finalize(f.ctx, FinalizeRequest{ReservationID: "r1", Attempts: ev}); !errors.Is(err, ErrInvalidEvidence) {
			t.Errorf("case %d: err = %v, want ErrInvalidEvidence", i, err)
		}
	}
	if f.state("r1") != StateHeld || f.count(`SELECT count(*) FROM ledger_entries WHERE kind <> 'hold'`) != 0 {
		t.Fatal("rejected evidence must not change the reservation")
	}
	// 调用方的兜底：不带证据并给出原因，已登记的 attempt 一律归为未知并冻结。
	r, err := f.l.Finalize(f.ctx, FinalizeRequest{ReservationID: "r1", DefaultAmbiguousReason: "invalid_evidence"})
	if err != nil || r.State != StateUsageUnknown {
		t.Fatalf("fallback finalize = %+v %v", r, err)
	}
	var reason string
	f.st.R.QueryRow(`SELECT reason FROM reconciliation_items`).Scan(&reason)
	if reason != "invalid_evidence" {
		t.Fatalf("reason = %q", reason)
	}
}

func ptr(v int64) *int64 { return &v }

func TestRequestTotalIsRoundedOnce(t *testing.T) {
	f := newFixture(t, 10_000)
	twin := ChainAttempt{Model: "mockllm/cheap-twin", Price: cheapPrice, MaxOutputTokens: 100}
	c := Candidate{Model: "mockllm/cheap-mini", Tier: "cheap", ReserveMicros: 1000,
		Chain: []ChainAttempt{{Model: "mockllm/cheap-mini", Price: cheapPrice, MaxOutputTokens: 100}, twin}}
	f.mustAdmit("r1", c)
	f.register("r1", 0, "mockllm/cheap-mini")
	f.register("r1", 1, "mockllm/cheap-twin")
	// 每个 attempt 5 个输入 token = 0.5 micro-USD：合计 1.0 只取整一次得 1；逐个取整会得到 2。
	failed := AttemptEvidence{AttemptNo: 0, UsageState: UsageReported, Outcome: "provider_error", StatusCode: 500, PromptTokens: 5}
	r := f.finalize("r1", failed, reported(1, 5, 0))
	if r.SettledMicros != 1 || r.OverrunMicros != 0 {
		t.Fatalf("finalize = %+v, want settled 1 without overrun", r)
	}
	var sum int64
	f.st.R.QueryRow(`SELECT sum(cost_micros) FROM attempts WHERE reservation_id = 'r1'`).Scan(&sum)
	if sum != 1 {
		t.Fatalf("attempt costs sum to %d, want the rounded total 1", sum)
	}
	f.verifyClean()
}

func TestAdmitRejectsInconsistentReserve(t *testing.T) {
	f := newFixture(t, 10_000)
	// cheap-mini、prompt 100、输出上限 100 的最坏成本是 50 micro-USD。
	if _, err := f.admit("r1", "cheap", cheapCand(49)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("reserve below the chain worst case: err = %v, want ErrInvalidRequest", err)
	}
	bad := cheapCand(100)
	bad.Chain = nil
	if _, err := f.admit("r2", "cheap", bad); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty chain: err = %v", err)
	}
	bad = cheapCand(100)
	bad.Model = "mockllm/std-plus"
	if _, err := f.admit("r3", "cheap", bad); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("chain head differs from candidate model: err = %v", err)
	}
	if f.count(`SELECT count(*) FROM reservations`) != 0 {
		t.Fatal("invalid admissions wrote rows")
	}
}

func TestDepartmentAccountOnPath(t *testing.T) {
	f := newFixture(t, 10_000)
	f.exec(`INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at) VALUES ('dept:platform', 'department', 'platform', NULL, 0, 0)`)
	a := f.mustAdmit("r1", cheapCand(100))
	// 路径账户：当天的额度账户（排在最前）、授权账户、部门账户。
	if len(a.Accounts) != 3 || a.Accounts[0].ID != "quota:alice:2026-11-27" || a.Accounts[1].ID != "grant:g-1" || a.Accounts[2].ID != "dept:platform" {
		t.Fatalf("accounts on path = %+v", a.Accounts)
	}
	f.register("r1", 0, "mockllm/cheap-mini")
	f.finalize("r1", reported(0, 100, 50))
	dept, _ := f.l.Balance(f.ctx, "dept:platform")
	if dept.SettledMicros != 30 || dept.HeldMicros != 0 {
		t.Fatalf("department balance = %+v", dept)
	}
	f.verifyClean()

	// 部门上限放不下时拒绝，即使 grant 仍有余量；NULL 上限从不阻塞（上面已覆盖）。
	f.exec(`UPDATE budget_accounts SET limit_micros = 60 WHERE id = 'dept:platform'`)
	_, err := f.admit("r2", "cheap", cheapCand(100))
	be, ok := IsBudgetInsufficient(err)
	if !ok || be.AccountID != "dept:platform" {
		t.Fatalf("err = %v, want department account to block", err)
	}
}

func TestOverrunLargerThanLimitKeepsInvariant(t *testing.T) {
	f := newFixture(t, 100)
	f.mustAdmit("r1", cheapCand(50))
	f.register("r1", 0, "mockllm/cheap-mini")
	r := f.finalize("r1", reported(0, 1000, 1000))
	if r.SettledMicros != 500 || r.OverrunMicros != 450 {
		t.Fatalf("finalize = %+v", r)
	}
	if b := f.balance(); b.SettledMicros != 500 || b.ExcessMicros != 450 {
		t.Fatalf("balance = %+v", b)
	}
	if _, err := f.admit("r2", "cheap", cheapCand(50)); err == nil {
		t.Fatal("account spent beyond its limit must refuse further admissions")
	}
	f.verifyClean()
}

func TestRegisterAttemptPositionMustMatchChain(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("r1", cheapCand(100))
	if err := f.l.RegisterAttempt(f.ctx, AttemptStart{ReservationID: "r1", AttemptNo: 1, Model: "mockllm/cheap-mini"}); !errors.Is(err, ErrModelNotApproved) {
		t.Fatalf("attempt beyond the chain: err = %v", err)
	}
	if err := f.l.RegisterAttempt(f.ctx, AttemptStart{ReservationID: "r1", AttemptNo: -1, Model: "mockllm/cheap-mini"}); !errors.Is(err, ErrModelNotApproved) {
		t.Fatalf("negative attempt number: err = %v", err)
	}
}

func TestVerifyDetectsConsistentButRogueEntries(t *testing.T) {
	f := newFixture(t, 10_000)
	f.mustAdmit("rel", cheapCand(100))
	f.finalize("rel")
	f.mustAdmit("set", cheapCand(100))
	f.register("set", 0, "mockllm/cheap-mini")
	f.finalize("set", reported(0, 100, 50))
	f.verifyClean()

	// 已释放的 reservation 上出现结算分录（余额同步修改，账户层面看不出来）。
	f.exec(`INSERT INTO ledger_entries (idem_key, account_id, reservation_id, kind, amount_micros, settled_delta_micros, actor_kind, actor_id, department_id, created_at)
		VALUES ('rogue-1', 'grant:g-1', 'rel', 'settle', 7, 7, 'system', 'gateway', 'platform', 0)`)
	f.exec(`UPDATE budget_accounts SET settled_micros = settled_micros + 7 WHERE id = 'grant:g-1'`)
	if rep, _ := f.l.Verify(f.ctx); rep.OK() {
		t.Fatal("settle entry on a released reservation not detected")
	}

	g := newFixture(t, 10_000)
	g.mustAdmit("set", cheapCand(100))
	g.register("set", 0, "mockllm/cheap-mini")
	g.finalize("set", reported(0, 100, 50))
	// 伪造 overrun：放松了数据库不变量却与实际结算不符。
	g.exec(`INSERT INTO ledger_entries (idem_key, account_id, reservation_id, kind, amount_micros, excess_delta_micros, actor_kind, actor_id, department_id, created_at)
		VALUES ('rogue-2', 'grant:g-1', 'set', 'overrun', 500, 500, 'system', 'gateway', 'platform', 0)`)
	g.exec(`UPDATE budget_accounts SET excess_micros = excess_micros + 500 WHERE id = 'grant:g-1'`)
	if rep, _ := g.l.Verify(g.ctx); rep.OK() {
		t.Fatal("rogue overrun on a settled reservation not detected")
	}

	h := newFixture(t, 10_000)
	h.mustAdmit("r1", cheapCand(100))
	h.exec(`UPDATE reservations SET accounts_json = '["grant:g-1","dept:ghost"]' WHERE id = 'r1'`)
	if rep, _ := h.l.Verify(h.ctx); rep.OK() {
		t.Fatal("reservation referencing an unknown account not detected")
	}
}
