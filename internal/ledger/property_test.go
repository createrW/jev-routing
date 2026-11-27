package ledger

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"

	"jevrouting/internal/pricing"
)

// TestRandomInterleavingsKeepZeroDrift 是 L1 范围的性质测试：并发随机交错准入、attempt 登记、
// 证据（含 provider usage、无 usage、未知 usage、overrun）与重复结算，最后漂移校验必须为零。
func TestRandomInterleavingsKeepZeroDrift(t *testing.T) {
	for _, seed := range []int64{1, 2, 3} {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			f := newFixture(t, 2_000_000)
			var wg sync.WaitGroup
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func(g int) {
					defer wg.Done()
					rng := rand.New(rand.NewSource(seed*100 + int64(g)))
					for i := 0; i < 25; i++ {
						runRandomRequest(t, f, rng, fmt.Sprintf("s%d-g%d-%d", seed, g, i))
					}
				}(g)
			}
			wg.Wait()
			f.verifyClean()
			states := map[string]int{}
			rows, err := f.st.R.Query(`SELECT state, count(*) FROM reservations GROUP BY state`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var st string
				var n int
				_ = rows.Scan(&st, &n)
				states[st] = n
			}
			rows.Close()
			overruns := f.count(`SELECT count(*) FROM ledger_entries WHERE kind = 'overrun'`)
			t.Logf("reservations by state %v, overruns %d", states, overruns)
			if states[StateSettled] == 0 || states[StateReleased] == 0 || states[StateUsageUnknown] == 0 || overruns == 0 {
				t.Fatalf("property run did not exercise every outcome: %v overruns=%d", states, overruns)
			}
			b := f.balance()
			if b.LimitMicros != nil && b.SettledMicros-b.ExcessMicros+b.HeldMicros > *b.LimitMicros {
				t.Fatalf("invariant violated: %+v", b)
			}
		})
	}
}

func runRandomRequest(t *testing.T, f *fixture, rng *rand.Rand, id string) {
	chain := []ChainAttempt{
		{Model: "mockllm/std-plus", Price: stdPrice, MaxOutputTokens: 200},
		{Model: "mockllm/cheap-mini", Price: cheapPrice, MaxOutputTokens: 200},
	}
	w := pricing.ReserveMicros(100, []pricing.AttemptBound{{Price: stdPrice, MaxOutputTokens: 200}, {Price: cheapPrice, MaxOutputTokens: 200}}, 512) + int64(rng.Intn(2000))
	cand := Candidate{Model: "mockllm/std-plus", Tier: "std", Chain: chain, ReserveMicros: w}
	if _, err := f.admit(id, "std", cand); err != nil {
		if !isInsufficient(err) {
			t.Errorf("admit %s: %v", id, err)
		}
		return
	}
	attempts := rng.Intn(3) // 0 表示准入后未发出
	var ev []AttemptEvidence
	for no := 0; no < attempts; no++ {
		model := chain[no%len(chain)].Model
		if err := f.l.RegisterAttempt(f.ctx, AttemptStart{ReservationID: id, AttemptNo: no, Model: model}); err != nil {
			t.Errorf("register %s/%d: %v", id, no, err)
			return
		}
		switch rng.Intn(4) {
		case 0:
			ev = append(ev, AttemptEvidence{AttemptNo: no, UsageState: UsageNoneDefinitive, Outcome: "provider_error", StatusCode: 500})
		case 1:
			d := int64(rng.Intn(50))
			ev = append(ev, AttemptEvidence{AttemptNo: no, UsageState: UsageAmbiguous, Outcome: "client_disconnect", StatusCode: 499, DeliveredOutputTokensEst: &d})
		default:
			// 偶尔给出远超预留的 usage，制造 overrun。
			p, c := int64(rng.Intn(400)), int64(rng.Intn(400))
			if rng.Intn(10) == 0 {
				p, c = 20_000, 20_000
			}
			ev = append(ev, reported(no, p, c))
		}
	}
	if rng.Intn(5) == 0 {
		ev = ev[:len(ev)/2] // 丢失部分证据（如进程崩溃），已登记却无证据的 attempt 归为未知
	}
	calls := 1 + rng.Intn(2) // 重复结算
	for i := 0; i < calls; i++ {
		if _, err := f.l.Finalize(f.ctx, FinalizeRequest{ReservationID: id, Attempts: ev}); err != nil {
			t.Errorf("finalize %s: %v", id, err)
		}
	}
}
