package ledger

import (
	"database/sql"
	"errors"
	"sync"
	"testing"

	"jevrouting/internal/pricing"
	"jevrouting/internal/store"
)

// bigStrong 是输出上限 1000 的 strong 单模型链：W ≥ 100×5 + 1000×20 = 20500 µ$。
func (f *fixture) admitBig(resID string, w int64) {
	f.t.Helper()
	c := Candidate{Model: "mockllm/strong-pro", Tier: "strong", ReserveMicros: w,
		Chain: []ChainAttempt{{Model: "mockllm/strong-pro", Price: strongPrice, MaxOutputTokens: 1000}}}
	if _, err := f.l.Admit(f.ctx, AdmitRequest{ReservationID: resID, GrantID: f.grantID, Candidates: []Candidate{c}, DesiredTier: "strong",
		PromptTokensEst: 100, MaxOutputTokens: 1000, TailAllowanceTokens: 512}); err != nil {
		f.t.Fatalf("admit %s: %v", resID, err)
	}
}

func ambiguous(no int, delivered *int64, outcome string) AttemptEvidence {
	return AttemptEvidence{AttemptNo: no, UsageState: UsageAmbiguous, Outcome: outcome, StatusCode: 499, DeliveredOutputTokensEst: delivered}
}

func i64(v int64) *int64 { return &v }

func (f *fixture) settled(resID string) int64 {
	f.t.Helper()
	var v int64
	if err := f.st.R.QueryRow(`SELECT settled_micros FROM reservations WHERE id = ?`, resID).Scan(&v); err != nil {
		f.t.Fatal(err)
	}
	return v
}

func TestProvisionalIsNeitherInputOnlyNorFullHold(t *testing.T) { // AE9
	f := newFixture(t, 1_000_000)
	f.admitBig("r1", 21000)
	f.register("r1", 0, "mockllm/strong-pro")
	if r := f.finalize("r1", ambiguous(0, i64(20), "client_disconnect")); r.State != StateUsageUnknown {
		t.Fatalf("state = %s", r.State)
	}
	if b := f.balance(); b.HeldMicros != 21000 || b.SettledMicros != 0 {
		t.Fatalf("usage_unknown must keep the full hold frozen: %+v", b)
	}
	res, err := f.l.ProvisionalSettle(f.ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	// 输入 100×5 = 500；输出 (20 已交付 + min(1000−20, 512) tail) × 20 = 10640 → 11140。
	inputOnly := int64(500)
	if res.State != StateProvisional || res.SettledMicros != 11140 || res.SettledMicros <= inputOnly || res.SettledMicros >= 21000 {
		t.Fatalf("provisional = %+v", res)
	}
	if b := f.balance(); b.HeldMicros != 0 || b.SettledMicros != 11140 {
		t.Fatalf("balance after provisional: %+v", b)
	}
	if f.count(`SELECT count(*) FROM reconciliation_items WHERE reservation_id = 'r1' AND status = 'open'`) != 1 {
		t.Fatal("the reconciliation item must stay open after provisional settlement")
	}
	if again, err := f.l.ProvisionalSettle(f.ctx, "r1"); err != nil || !again.AlreadyFinal || again.SettledMicros != 11140 {
		t.Fatalf("repeat provisional: %+v %v", again, err)
	}
	f.verifyClean()
}

func TestProvisionalWithoutEvidenceTakesWholeHold(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.admitBig("r1", 21000)
	f.register("r1", 0, "mockllm/strong-pro")
	if _, err := f.l.Finalize(f.ctx, FinalizeRequest{ReservationID: "r1", DefaultAmbiguousReason: "crash_no_evidence"}); err != nil {
		t.Fatal(err)
	}
	var reason string
	f.st.R.QueryRow(`SELECT reason FROM reconciliation_items WHERE reservation_id = 'r1'`).Scan(&reason)
	if reason != "crash_no_evidence" {
		t.Fatalf("item reason = %q", reason)
	}
	res, err := f.l.ProvisionalSettle(f.ctx, "r1")
	if err != nil || res.SettledMicros != 21000 {
		t.Fatalf("crash without evidence must charge the whole hold: %+v %v", res, err)
	}
	f.verifyClean()
}

func TestProvisionalWithReportedFallback(t *testing.T) {
	f := newFixture(t, 1_000_000)
	c := Candidate{Model: "mockllm/strong-pro", Tier: "strong", ReserveMicros: 31000, Chain: []ChainAttempt{
		{Model: "mockllm/strong-pro", Price: strongPrice, MaxOutputTokens: 1000},
		{Model: "mockllm/cheap-mini", Price: cheapPrice, MaxOutputTokens: 1000}}}
	if _, err := f.l.Admit(f.ctx, AdmitRequest{ReservationID: "r1", GrantID: f.grantID, Candidates: []Candidate{c}, DesiredTier: "strong",
		PromptTokensEst: 100, MaxOutputTokens: 1000, TailAllowanceTokens: 512}); err != nil {
		t.Fatal(err)
	}
	f.register("r1", 0, "mockllm/strong-pro")
	f.register("r1", 1, "mockllm/cheap-mini")
	f.finalize("r1", ambiguous(0, i64(0), "timeout"), reported(1, 100, 300))
	res, err := f.l.ProvisionalSettle(f.ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	// fallback 实际：100×0.1 + 300×0.4 = 130；primary 临时：500 + 512×20 = 10740。
	if res.SettledMicros != 130+10740 {
		t.Fatalf("settled = %d", res.SettledMicros)
	}
	if n := f.count(`SELECT count(*) FROM ledger_entries WHERE reservation_id = 'r1' AND kind = 'settle' AND account_id = 'grant:g-1'`); n != 1 {
		t.Fatalf("settle entries on the grant account = %d", n)
	}
	f.verifyClean()
}

func TestLateUsageAdjustsProvisionalToActual(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.admitBig("r1", 21000)
	f.register("r1", 0, "mockllm/strong-pro")
	f.finalize("r1", ambiguous(0, i64(20), "client_disconnect"))
	if _, err := f.l.ProvisionalSettle(f.ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	res, err := f.l.ResolveAttempt(f.ctx, ResolveRequest{ReservationID: "r1", AttemptNo: 0, PromptTokens: 80, CompletionTokens: 50, BifrostLogID: "log-1"})
	if err != nil {
		t.Fatal(err)
	}
	// 实际 = 80×5 + 50×20 = 1400；adjust = 1400 − 11140。
	if res.State != StateReconciled || res.SettledMicros != 1400 || f.balance().SettledMicros != 1400 {
		t.Fatalf("late usage: %+v balance %+v", res, f.balance())
	}
	var amount int64
	var reason, actor string
	f.st.R.QueryRow(`SELECT amount_micros, reason, actor_id FROM ledger_entries WHERE reservation_id = 'r1' AND kind = 'adjust'`).Scan(&amount, &reason, &actor)
	if amount != 1400-11140 || reason != ResolutionLateUsage || actor != ActorReconciler {
		t.Fatalf("adjust entry = %d %s %s", amount, reason, actor)
	}
	var status, resolution string
	f.st.R.QueryRow(`SELECT status, resolution FROM reconciliation_items WHERE reservation_id = 'r1'`).Scan(&status, &resolution)
	if status != "resolved" || resolution != ResolutionLateUsage {
		t.Fatalf("item = %s/%s", status, resolution)
	}
	if again, err := f.l.ResolveAttempt(f.ctx, ResolveRequest{ReservationID: "r1", AttemptNo: 0, PromptTokens: 80, CompletionTokens: 50}); err != nil || !again.AlreadyFinal {
		t.Fatalf("repeat resolve: %+v %v", again, err)
	}
	f.verifyClean()
}

func TestLateUsageBeyondLimitIsRecordedAsExcess(t *testing.T) {
	f := newFixture(t, 22000)
	f.admitBig("r1", 21000)
	f.register("r1", 0, "mockllm/strong-pro")
	f.finalize("r1", ambiguous(0, i64(10), "timeout"))
	if _, err := f.l.ProvisionalSettle(f.ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	// 实际 1000 输入 + 2000 输出 → 5000 + 40000 = 45000，远超上限 22000。
	res, err := f.l.ResolveAttempt(f.ctx, ResolveRequest{ReservationID: "r1", AttemptNo: 0, PromptTokens: 1000, CompletionTokens: 2000})
	if err != nil {
		t.Fatal(err)
	}
	b := f.balance()
	if res.SettledMicros != 45000 || b.SettledMicros != 45000 || b.SettledMicros-b.ExcessMicros+b.HeldMicros > 22000 || b.ExcessMicros == 0 {
		t.Fatalf("late usage above the limit: %+v balance %+v", res, b)
	}
	// 超支阻止后续准入。
	if _, err := f.admit("r2", "cheap", cheapCand(100)); err == nil {
		t.Fatal("admission must be blocked after an overrun")
	}
	f.verifyClean()
}

func TestResolveBeforeProvisionalSettlesActual(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.admitBig("r1", 21000)
	f.register("r1", 0, "mockllm/strong-pro")
	f.finalize("r1", AttemptEvidence{AttemptNo: 0, UsageState: UsageAmbiguous, Outcome: "no_usage", StatusCode: 200, DeliveredOutputTokensEst: i64(40)})
	res, err := f.l.ResolveAttempt(f.ctx, ResolveRequest{ReservationID: "r1", AttemptNo: 0, PromptTokens: 90, CompletionTokens: 40})
	if err != nil || res.State != StateSettled || res.SettledMicros != 90*5+40*20 {
		t.Fatalf("resolve usage_unknown: %+v %v", res, err)
	}
	if b := f.balance(); b.HeldMicros != 0 || b.SettledMicros != 1250 {
		t.Fatalf("balance: %+v", b)
	}
	f.verifyClean()
}

func TestSweptReservationRecheck(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.admitBig("r1", 21000)
	f.admitBig("r2", 21000)
	for _, id := range []string{"r1", "r2"} {
		r, err := f.l.Finalize(f.ctx, FinalizeRequest{ReservationID: id, SweepReason: SweepReasonNoAttempts})
		if err != nil || r.State != StateReleased || len(r.ReconciliationItems) != 1 {
			t.Fatalf("sweep %s: %+v %v", id, r, err)
		}
	}
	if b := f.balance(); b.HeldMicros != 0 || b.SettledMicros != 0 {
		t.Fatalf("swept reservations must release their holds: %+v", b)
	}
	// r1：复核时在 Bifrost 日志中发现了成功的调用 → 补记 attempt 并按实际计费。
	if _, err := f.l.ResolveAttempt(f.ctx, ResolveRequest{ReservationID: "r1", AttemptNo: 0, Model: "mockllm/cheap-mini", PromptTokens: 10, CompletionTokens: 10}); !errors.Is(err, ErrModelNotApproved) {
		t.Fatalf("a model outside the approved chain must be refused: %v", err)
	}
	res, err := f.l.ResolveAttempt(f.ctx, ResolveRequest{ReservationID: "r1", AttemptNo: 0, Model: "mockllm/strong-pro", PromptTokens: 100, CompletionTokens: 100})
	if err != nil || res.State != StateReconciled || res.SettledMicros != 2500 {
		t.Fatalf("recheck found usage: %+v %v", res, err)
	}
	// r2：复核没有发现调用 → 接受释放结果。
	var item string
	f.st.R.QueryRow(`SELECT id FROM reconciliation_items WHERE reservation_id = 'r2'`).Scan(&item)
	state, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorSystem, ActorID: ActorReconciler, Reason: "no matching Bifrost log after grace"})
	if err != nil || state != StateReleased {
		t.Fatalf("accept swept release: %s %v", state, err)
	}
	if f.count(`SELECT count(*) FROM reconciliation_items WHERE status = 'open'`) != 0 {
		t.Fatal("all items should be resolved")
	}
	f.verifyClean()
}

func TestManualAdjustmentRules(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.admitBig("r1", 21000)
	f.register("r1", 0, "mockllm/strong-pro")
	f.finalize("r1", ambiguous(0, i64(20), "client_disconnect"))
	var item string
	f.st.R.QueryRow(`SELECT id FROM reconciliation_items WHERE reservation_id = 'r1'`).Scan(&item)
	if _, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorPrincipal, ActorID: "olivia", Reason: "x", AdjustMicros: -100}); !errors.Is(err, ErrAdjustmentInvalid) {
		t.Fatalf("adjusting a frozen usage_unknown reservation: %v", err)
	}
	if _, err := f.l.ProvisionalSettle(f.ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorPrincipal, ActorID: "alice", Reason: "mine", AdjustMicros: -11140}); !errors.Is(err, ErrSelfAdjustment) {
		t.Fatalf("applicant adjusting own charge: %v", err)
	}
	if _, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorPrincipal, ActorID: "olivia", AdjustMicros: -1}); !errors.Is(err, ErrAdjustmentInvalid) {
		t.Fatalf("adjustment without reason: %v", err)
	}
	if _, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorPrincipal, ActorID: "olivia", Reason: "x", AdjustMicros: -20000}); !errors.Is(err, ErrAdjustmentInvalid) {
		t.Fatalf("negative total: %v", err)
	}
	state, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorPrincipal, ActorID: "olivia", Reason: "客户端确认只收到少量输出", AdjustMicros: -5000})
	if err != nil || state != StateReconciled || f.settled("r1") != 11140-5000 || f.balance().SettledMicros != 6140 {
		t.Fatalf("manual adjust: %s %v settled %d", state, err, f.settled("r1"))
	}
	var actorKind, actorID, reason, itemRef string
	f.st.R.QueryRow(`SELECT actor_kind, actor_id, reason, reconciliation_item_id FROM ledger_entries WHERE kind = 'adjust'`).Scan(&actorKind, &actorID, &reason, &itemRef)
	if actorKind != store.ActorPrincipal || actorID != "olivia" || reason == "" || itemRef != item {
		t.Fatalf("adjust entry provenance: %s %s %q %s", actorKind, actorID, reason, itemRef)
	}
	if _, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorPrincipal, ActorID: "olivia", Reason: "again", AdjustMicros: -1}); !errors.Is(err, ErrItemNotOpen) {
		t.Fatalf("second resolution: %v", err)
	}
	f.verifyClean()
}

func TestConcurrentReconciliationTakesEffectOnce(t *testing.T) { // AE6
	for round := 0; round < 10; round++ {
		f := newFixture(t, 1_000_000)
		f.admitBig("r1", 21000)
		f.register("r1", 0, "mockllm/strong-pro")
		f.finalize("r1", ambiguous(0, i64(20), "client_disconnect"))
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for i := 0; i < 4; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				if _, err := f.l.ProvisionalSettle(f.ctx, "r1"); err != nil && !errors.Is(err, store.ErrBusy) {
					errs <- err
				}
			}()
			go func() {
				defer wg.Done()
				if _, err := f.l.ResolveAttempt(f.ctx, ResolveRequest{ReservationID: "r1", AttemptNo: 0, PromptTokens: 80, CompletionTokens: 50}); err != nil && !errors.Is(err, store.ErrBusy) {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: %v", round, err)
		}
		// 无论先临时结算再迟到 usage，还是先确认 usage，最终都按实际 1400 计费且只计一次。
		if s := f.settled("r1"); s != 1400 || f.balance().SettledMicros != 1400 {
			t.Fatalf("round %d: settled %d balance %+v state %s", round, s, f.balance(), f.state("r1"))
		}
		f.verifyClean()
	}
}

// 预留仍是 usage_unknown 时接受对账项会让 W 永久冻结，必须被拒绝，且对账项保持 open。
func TestAcceptRefusedWhileReservationFrozen(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.admitBig("r1", 21000)
	f.register("r1", 0, "mockllm/strong-pro")
	f.finalize("r1", ambiguous(0, i64(20), "client_disconnect"))
	var item string
	f.st.R.QueryRow(`SELECT id FROM reconciliation_items WHERE reservation_id = 'r1'`).Scan(&item)
	if _, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorPrincipal, ActorID: "olivia", Reason: "x"}); !errors.Is(err, ErrAdjustmentInvalid) {
		t.Fatalf("accepting an item of a frozen reservation: %v", err)
	}
	if f.count(`SELECT count(*) FROM reconciliation_items WHERE id = '`+item+`' AND status = 'open'`) != 1 {
		t.Fatal("the item must stay open")
	}
}

// settled 预留上的 cost_mismatch 项：正向与负向调整后转为 reconciled，Verify 零漂移。
func TestAdjustOnSettledReservationKeepsLedgerClean(t *testing.T) {
	for _, tc := range []struct {
		name   string
		adjust int64
	}{{"negative", -300}, {"positive", 700}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, 1_000_000)
			f.admitBig("r1", 21000)
			f.register("r1", 0, "mockllm/strong-pro")
			if r := f.finalize("r1", reported(0, 100, 100)); r.State != StateSettled {
				t.Fatalf("setup: %+v", r)
			}
			before := f.settled("r1")
			f.exec(`INSERT INTO reconciliation_items (id, reservation_id, attempt_no, kind, reason, status, created_at, updated_at)
				VALUES ('item-cm', 'r1', 0, 'cost_mismatch', 'cost differs from Bifrost log', 'open', 1, 1)`)
			state, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: "item-cm", ActorKind: store.ActorPrincipal, ActorID: "olivia",
				Reason: "按 Bifrost 日志修正", AdjustMicros: tc.adjust})
			if err != nil || state != StateReconciled || f.state("r1") != StateReconciled || f.settled("r1") != before+tc.adjust {
				t.Fatalf("adjust settled: %s %v state %s settled %d", state, err, f.state("r1"), f.settled("r1"))
			}
			f.verifyClean()
		})
	}
}

// released 预留（清扫释放）经运维调整记账后同样转为 reconciled，Verify 零漂移。
func TestAdjustOnReleasedReservationKeepsLedgerClean(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.admitBig("r1", 21000)
	if r, err := f.l.Finalize(f.ctx, FinalizeRequest{ReservationID: "r1", SweepReason: SweepReasonNoAttempts}); err != nil || r.State != StateReleased {
		t.Fatalf("sweep: %+v %v", r, err)
	}
	var item string
	f.st.R.QueryRow(`SELECT id FROM reconciliation_items WHERE reservation_id = 'r1'`).Scan(&item)
	state, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: item, ActorKind: store.ActorPrincipal, ActorID: "olivia", Reason: "确认已有调用产生费用", AdjustMicros: 2500})
	if err != nil || state != StateReconciled || f.state("r1") != StateReconciled || f.settled("r1") != 2500 {
		t.Fatalf("adjust released: %s %v state %s settled %d", state, err, f.state("r1"), f.settled("r1"))
	}
	f.verifyClean()
}

// 人工调整的金额有上限，超出时不读任何对账项、不写任何分录（KTD15）。
func TestAdjustmentAmountIsBounded(t *testing.T) {
	f := newFixture(t, 1_000_000)
	for _, amount := range []int64{MaxAdjustMicros + 1, -MaxAdjustMicros - 1} {
		_, err := f.l.ResolveItem(f.ctx, ItemAction{ItemID: "missing", ActorKind: "principal", ActorID: "olivia", Reason: "核对", AdjustMicros: amount})
		if !errors.Is(err, ErrAdjustmentInvalid) {
			t.Fatalf("amount %d: err = %v", amount, err)
		}
	}
	if n := f.count(`SELECT count(*) FROM ledger_entries`); n != 0 {
		t.Fatalf("entries written: %d", n)
	}
}

// 迟到 usage 与同单其他 attempt 按整单统一 AllocateRounded 取整，不因逐个取整产生 1 micro-USD 偏差。
func TestLateUsageAllocatesRoundedOnceAcrossAttempts(t *testing.T) {
	f := newFixture(t, 1_000_000)
	// cheapPrice: input=100_000/Mtok, output=400_000/Mtok; 1 input=0.1 pico-micro, 1 output=0.4 pico-micro
	// 1 input + 1 output = 0.5 micro-USD (500_000 pico)。
	// 若两 attempt 均 1 input + 1 output，精确合计 1.0 micro-USD；但若是 1.4 + 1.4 = 2.8 -> 整单取整应为 3（而非 1+1=2）。
	// 取 input=14, output=0 -> 1.4 micro-USD/attempt!
	c := Candidate{Model: "mockllm/cheap-mini", Tier: "cheap", ReserveMicros: 2000, Chain: []ChainAttempt{
		{Model: "mockllm/cheap-mini", Price: cheapPrice, MaxOutputTokens: 1000},
		{Model: "mockllm/cheap-mini", Price: cheapPrice, MaxOutputTokens: 1000}}}
	if _, err := f.l.Admit(f.ctx, AdmitRequest{ReservationID: "r1", GrantID: f.grantID, Candidates: []Candidate{c}, DesiredTier: "cheap",
		PromptTokensEst: 14, MaxOutputTokens: 1000, TailAllowanceTokens: 512}); err != nil {
		t.Fatal(err)
	}
	f.register("r1", 0, "mockllm/cheap-mini")
	f.register("r1", 1, "mockllm/cheap-mini")
	// a0 明确上报 14 input + 0 output (1.4µ$ -> 1µ$)，a1 断连未知。
	f.finalize("r1", reported(0, 14, 0), ambiguous(1, i64(0), "timeout"))
	if _, err := f.l.ProvisionalSettle(f.ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	// a1 迟到上报 14 input + 0 output (1.4µ$)：整单精确合计 2.8µ$ -> 四舍五入为 3µ$。
	res, err := f.l.ResolveAttempt(f.ctx, ResolveRequest{ReservationID: "r1", AttemptNo: 1, PromptTokens: 14, CompletionTokens: 0})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateReconciled || res.SettledMicros != 3 {
		t.Fatalf("late usage rounding = %+v, want settled=3 (rounded once across attempts)", res)
	}
	f.verifyClean()
}

// 未知单价的模型结算时 cost_micros 保持 NULL 且 pricing_known=0（不填 0 假装免费），账本仍保持零漂移。
func TestUnpricedAttemptKeepsNullCostAndZeroDrift(t *testing.T) {
	f := newFixture(t, 1_000_000)
	unpriced := pricing.Price{Unpriced: true}
	c := Candidate{Model: "self/llama", Tier: "std", ReserveMicros: 0,
		Chain: []ChainAttempt{{Model: "self/llama", Price: unpriced, MaxOutputTokens: 1024}}}
	if _, err := f.l.Admit(f.ctx, AdmitRequest{ReservationID: "r-unp", GrantID: f.grantID, Candidates: []Candidate{c}, DesiredTier: "std",
		PromptTokensEst: 100, MaxOutputTokens: 1024, TailAllowanceTokens: 512}); err != nil {
		t.Fatalf("admit unpriced: %v", err)
	}
	f.register("r-unp", 0, "self/llama")
	res := f.finalize("r-unp", reported(0, 120, 45))
	if res.State != StateSettled || res.SettledMicros != 0 {
		t.Fatalf("finalize unpriced = %+v, want StateSettled and SettledMicros=0", res)
	}
	var cost sql.NullInt64
	var pricingKnown int
	var prompt, completion int64
	if err := f.st.R.QueryRow(`SELECT cost_micros, pricing_known, prompt_tokens, completion_tokens FROM attempts WHERE reservation_id = 'r-unp'`).
		Scan(&cost, &pricingKnown, &prompt, &completion); err != nil {
		t.Fatal(err)
	}
	if cost.Valid || pricingKnown != 0 || prompt != 120 || completion != 45 {
		t.Fatalf("attempt = cost:%+v pricingKnown:%d tokens:%d/%d", cost, pricingKnown, prompt, completion)
	}
	f.verifyClean()
}
