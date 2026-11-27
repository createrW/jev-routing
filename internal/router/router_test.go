package router

import (
	"context"
	"testing"
	"time"

	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
)

// fakeClassifier 返回预设的结果或错误。
type fakeClassifier struct {
	res *jev.Result
	err error
}

func (f fakeClassifier) Classify(context.Context, jev.Input) (*jev.Result, error) {
	return f.res, f.err
}

func answer(task string, p, conf, complexity float64) *jev.Result {
	probs := map[string]float64{}
	for _, n := range jev.TaskTypes() {
		probs[n] = (1 - p) / 5
	}
	probs[task] = p
	return &jev.Result{Mode: "real", Model: "jev-1.14.0", ContentSent: true, CharsSent: 42,
		TaskType:   jev.ChoiceAnswer{Choice: task, Confidence: conf, Probabilities: probs},
		Complexity: jev.ScoreAnswer{Score: complexity, Confidence: 0.5},
		Usage:      jev.Usage{InputTokens: 400, OutputTokens: 40}}
}

func defaultCfg(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`
departments: []
principals: []
router:
  static_default_tier: cheap
  static_rules:
    - name: tools
      has_tools: true
      tier: std
    - name: code
      keywords_any: ["func ", "def "]
      tier: std
    - name: long_prompt
      min_prompt_tokens: 6000
      tier: strong
    - name: reasoning
      keywords_any: ["prove", "证明"]
      tier: strong
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newRouter(t *testing.T, c jev.Classifier) *Router {
	cfg := defaultCfg(t)
	return New(c, cfg.Router, cfg.Jev)
}

var plain = Signals{PromptTokensEst: 50, LastUserMessage: "what is the capital of France"}

func TestJevMappingAndComplexityUpgrade(t *testing.T) {
	cases := []struct {
		task       string
		complexity float64
		want       models.Tier
	}{
		{"simple_qa", 1, models.TierCheap},
		{"coding", 1, models.TierStd},
		{"complex_reasoning", 1, models.TierStrong},
		{"simple_qa", 3.19, models.TierStrong}, // complexity ≥ 3 升到 strong
	}
	for _, c := range cases {
		d := newRouter(t, fakeClassifier{res: answer(c.task, 0.9, 0.8, c.complexity)}).Decide(context.Background(), StrategyJev, plain, jev.Input{})
		if d.DesiredTier != c.want || d.Source != SourceJev {
			t.Errorf("%s/%v => %s via %s (%s), want %s via jev", c.task, c.complexity, d.DesiredTier, d.Source, d.Reason, c.want)
		}
		if d.Jev == nil || d.Jev.Note == "" || d.Jev.Calibration == "" || d.Jev.TaskType != c.task {
			t.Errorf("decision must carry the raw Jev answer and the probability/calibration notes: %+v", d.Jev)
		}
	}
}

func TestThresholdUsesProbabilityNotConfidence(t *testing.T) {
	d := newRouter(t, fakeClassifier{res: answer("coding", 0.55, 0.9, 1)}).Decide(context.Background(), StrategyJev, plain, jev.Input{})
	if d.Source != SourceStaticFallback || d.Reason != ReasonJevLowProbability {
		t.Errorf("p=0.55 < 0.6: %s/%s, want static_fallback/jev_low_probability", d.Source, d.Reason)
	}
	d = newRouter(t, fakeClassifier{res: answer("coding", 0.9, 0.02, 1)}).Decide(context.Background(), StrategyJev, plain, jev.Input{})
	if d.Source != SourceJev || d.DesiredTier != models.TierStd {
		t.Errorf("low confidence but p=0.9 must still be trusted: %s/%s %s", d.Source, d.Reason, d.DesiredTier)
	}
}

func TestJevFailuresFallBackToStaticWithReason(t *testing.T) {
	cases := map[jev.ErrorKind]string{
		jev.KindTimeout:         ReasonJevTimeout,
		jev.KindRateLimited:     ReasonJevRateLimited,
		jev.KindOverloaded:      ReasonJevOverloaded,
		jev.KindInvalidResponse: ReasonJevInvalidResponse,
		jev.KindCircuitOpen:     ReasonJevCircuitOpen,
		jev.KindNotSendable:     ReasonJevSkippedSensitive,
		jev.KindAuth:            ReasonJevError,
	}
	for kind, reason := range cases {
		sig := Signals{PromptTokensEst: 50, HasTools: true, LastUserMessage: "call the weather tool"}
		d := newRouter(t, fakeClassifier{err: &jev.Error{Kind: kind}}).Decide(context.Background(), StrategyJev, sig, jev.Input{})
		if d.Source != SourceStaticFallback || d.Reason != reason || d.DesiredTier != models.TierStd {
			t.Errorf("%s: %s/%s %s, want static_fallback/%s std (static tools rule)", kind, d.Source, d.Reason, d.DesiredTier, reason)
		}
		if d.StaticRule != "tools" {
			t.Errorf("%s: fallback should record the static rule that fired, got %q", kind, d.StaticRule)
		}
	}
	d := newRouter(t, nil).Decide(context.Background(), StrategyJev, plain, jev.Input{})
	if d.Source != SourceStaticFallback || d.Reason != ReasonJevDisabled {
		t.Errorf("jev.mode=off: %s/%s", d.Source, d.Reason)
	}
}

// TestJevTimeoutFallbackStillPassesPolicyFilters 覆盖 AE8：Jev 超时回退到静态规则后，候选仍经过同一套权限、能力与成本上限过滤。
func TestJevTimeoutFallbackStillPassesPolicyFilters(t *testing.T) {
	m := jev.NewMock(4000)
	r := newRouter(t, m)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// 15500 + 1024 输出 > cheap-mini 的 16000 上下文：回退路由也必须被能力过滤挡住。
	sig := Signals{PromptTokensEst: 15500, LastUserMessage: "a very long question"}
	d := r.Decide(ctx, StrategyJev, sig, jev.Input{LastUserMessage: "a very long question", MockFault: "timeout"})
	if d.Source != SourceStaticFallback || d.Reason != ReasonJevTimeout || d.DesiredTier != models.TierStrong {
		t.Fatalf("decision = %+v, want static_fallback/jev_timeout strong (long prompt rule)", d)
	}
	reg, err := models.Load("../../config/models.yaml", func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	g := policy.Grant{Models: []string{"mockllm/cheap-mini", "mockllm/std-plus"}, BudgetPolicy: "downgrade"}
	p := policy.Prepare(reg.Models(), g, policy.Features{PromptTokensEst: sig.PromptTokensEst}, policy.Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 1024, TailAllowanceTokens: 512}, policy.Budget{Unlimited: true})
	cands, _ := p.Plan(d.DesiredTier, g)
	for _, c := range cands {
		if c.Model == "mockllm/strong-pro" {
			t.Fatalf("fallback route bypassed the grant scope: %v", cands)
		}
		if c.Model == "mockllm/cheap-mini" {
			t.Fatalf("15500-token prompt must not route to the 16k-context cheap model: %v", cands)
		}
	}
	if len(cands) == 0 || cands[0].Model != "mockllm/std-plus" {
		t.Fatalf("candidates = %+v, want std-plus (the only permitted, capable model)", cands)
	}
}

func TestStaticRules(t *testing.T) {
	r := newRouter(t, nil)
	cases := []struct {
		sig  Signals
		tier models.Tier
		rule string
	}{
		{Signals{PromptTokensEst: 50, HasTools: true, LastUserMessage: "x"}, models.TierStd, "tools"},
		{Signals{PromptTokensEst: 50, LastUserMessage: "why does this def fail"}, models.TierStd, "code"},
		{Signals{PromptTokensEst: 9000, LastUserMessage: "x"}, models.TierStrong, "long_prompt"},
		{Signals{PromptTokensEst: 50, LastUserMessage: "Please PROVE it"}, models.TierStrong, "reasoning"},
		{plain, models.TierCheap, ""},
	}
	for _, c := range cases {
		d := r.Decide(context.Background(), StrategyStatic, c.sig, jev.Input{})
		if d.DesiredTier != c.tier || d.Source != SourceStatic || d.StaticRule != c.rule {
			t.Errorf("%+v => %s %s rule=%q, want %s rule=%q", c.sig, d.DesiredTier, d.Source, d.StaticRule, c.tier, c.rule)
		}
	}
}

func TestFixedStrategiesNeverExceedTheirTier(t *testing.T) {
	r := newRouter(t, fakeClassifier{res: answer("complex_reasoning", 0.99, 0.99, 4)})
	if d := r.Decide(context.Background(), StrategyFixedCheap, plain, jev.Input{}); d.DesiredTier != models.TierCheap || d.Source != SourceFixed || d.Jev != nil {
		t.Errorf("fixed_cheap = %+v", d)
	}
	d := r.Decide(context.Background(), StrategyFixedStrong, plain, jev.Input{})
	if d.DesiredTier != models.TierStrong || d.Source != SourceFixed {
		t.Fatalf("fixed_strong = %+v", d)
	}
	reg, _ := models.Load("../../config/models.yaml", func(string) string { return "" })
	ids := []string{}
	for _, m := range reg.Models() {
		ids = append(ids, m.ID)
	}
	g := policy.Grant{Models: ids, BudgetPolicy: "downgrade"}
	p := policy.Prepare(reg.Models(), g, policy.Features{PromptTokensEst: 50}, policy.Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 1024, TailAllowanceTokens: 512}, policy.Budget{Unlimited: true})
	cands, _ := p.Plan(d.DesiredTier, g)
	if len(cands) != 3 || cands[0].Tier != models.TierStrong || cands[2].Tier != models.TierCheap {
		t.Fatalf("fixed_strong candidates = %+v: strong first, lower tiers available for budget downgrade only", cands)
	}
}

func TestRoutingCostOnlyForRealCalls(t *testing.T) {
	d := newRouter(t, fakeClassifier{res: answer("simple_qa", 0.9, 0.9, 1)}).Decide(context.Background(), StrategyJev, plain, jev.Input{})
	// 400 个输入 token × $0.042/Mtok = 16.8e-6 USD → 向上取整 17 micro-USD
	if d.RoutingCostMicros != 17 || !d.JevContentSent || d.JevCharsSent != 42 {
		t.Errorf("real call routing cost = %d sent=%v chars=%d", d.RoutingCostMicros, d.JevContentSent, d.JevCharsSent)
	}
	d = newRouter(t, jev.NewMock(4000)).Decide(context.Background(), StrategyJev, plain, jev.Input{LastUserMessage: plain.LastUserMessage})
	if d.RoutingCostMicros != 0 || d.JevContentSent {
		t.Errorf("mock must not report routing cost or content sent: %+v", d)
	}
}

func TestJevFailureAfterSendStillRecordsContentSent(t *testing.T) {
	err := &jev.Error{Kind: jev.KindTimeout, ContentSent: true, CharsSent: 17}
	d := newRouter(t, fakeClassifier{err: err}).Decide(context.Background(), StrategyJev, plain, jev.Input{})
	if !d.JevContentSent || d.JevCharsSent != 17 {
		t.Fatalf("content already sent must be traced even when the call fails: sent=%v chars=%d", d.JevContentSent, d.JevCharsSent)
	}
}
