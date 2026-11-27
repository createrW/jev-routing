package policy

import (
	"slices"
	"testing"

	"jevrouting/internal/models"
	"jevrouting/internal/pricing"
)

const testRegistry = `
providers:
  - name: mockllm
    custom_base_provider: openai
    base_url: http://127.0.0.1:1
    keyless: true
models:
  - id: mockllm/cheap-mini
    tier: cheap
    input_micro_usd_per_mtok: 100000
    output_micro_usd_per_mtok: 400000
    context_window: 16000
    max_output_tokens: 4096
    supports: {stream: true, tools: false, vision: false, json: true}
  - id: mockllm/cheap-plus
    tier: cheap
    input_micro_usd_per_mtok: 200000
    output_micro_usd_per_mtok: 800000
    context_window: 32000
    max_output_tokens: 4096
    supports: {stream: true, tools: true, vision: false, json: true}
  - id: mockllm/std-plus
    tier: std
    input_micro_usd_per_mtok: 1000000
    output_micro_usd_per_mtok: 4000000
    context_window: 64000
    max_output_tokens: 8192
    supports: {stream: true, tools: true, vision: false, json: true}
  - id: mockllm/strong-pro
    tier: strong
    input_micro_usd_per_mtok: 5000000
    output_micro_usd_per_mtok: 20000000
    context_window: 128000
    max_output_tokens: 16384
    supports: {stream: true, tools: true, vision: true, json: true}
`

var settings = Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 1024, TailAllowanceTokens: 512}

var allIDs = []string{"mockllm/cheap-mini", "mockllm/cheap-plus", "mockllm/std-plus", "mockllm/strong-pro"}

func registry(t *testing.T) []models.Model {
	t.Helper()
	reg, err := models.Parse([]byte(testRegistry), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return reg.Models()
}

var unlimited = Budget{Unlimited: true}

func modelIDs(cs []Candidate) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Model)
	}
	return out
}

func excludedReason(ex []Exclusion, model string) string {
	for _, e := range ex {
		if e.Model == model {
			return e.Reason()
		}
	}
	return ""
}

func singleW(t *testing.T, all []models.Model, id string, f Features) int64 {
	t.Helper()
	for _, m := range all {
		if m.ID == id {
			return pricing.WorstCaseMicros(m.Price, f.PromptTokensEst, EffectiveOutput(f.RequestedOutput(settings.DefaultMaxOutputTokens)))
		}
	}
	t.Fatalf("no model %s", id)
	return 0
}

func TestScopeLimitedExcludesUnpermittedDesiredTier(t *testing.T) {
	all := registry(t)
	g := Grant{Models: []string{"mockllm/cheap-mini", "mockllm/cheap-plus", "mockllm/std-plus"}, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100}, settings, unlimited)
	if p.Rejection != nil {
		t.Fatalf("unexpected rejection %v", p.Rejection)
	}
	if r := excludedReason(p.Excluded, "mockllm/strong-pro"); r != "permission/scope_limited" {
		t.Fatalf("strong exclusion = %q", r)
	}
	cands, _ := p.Plan(models.TierStrong, g)
	if got := modelIDs(cands); !slices.Equal(got, []string{"mockllm/std-plus", "mockllm/cheap-mini", "mockllm/cheap-plus"}) {
		t.Fatalf("candidates = %v, want [std, cheap (cheapest first)]", got)
	}
}

func TestCapabilityFiltersContextAndTools(t *testing.T) {
	all := registry(t)
	g := Grant{Models: allIDs, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 30_000}, settings, unlimited)
	if r := excludedReason(p.Excluded, "mockllm/cheap-mini"); r != "capability/context" {
		t.Fatalf("30k prompt on 16k model: %q", r)
	}
	if r := excludedReason(p.Excluded, "mockllm/cheap-plus"); r != "" {
		t.Fatalf("cheap-plus (32k) should stay capable, got %q", r)
	}
	p = Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, settings, unlimited)
	if r := excludedReason(p.Excluded, "mockllm/cheap-mini"); r != "capability/tools" {
		t.Fatalf("tools on a model without tools: %q", r)
	}
	p = Prepare(all, g, Features{PromptTokensEst: 100, NeedsVision: true}, settings, unlimited)
	if got := len(p.Capable); got != 1 || p.Capable[0].ID != "mockllm/strong-pro" {
		t.Fatalf("vision request capable set = %v", p.Capable)
	}
}

func TestDesiredStrongWithCheapOnlyBudgetOrdersAllAndFallbacksNeverPricier(t *testing.T) { // AE7
	all := registry(t)
	g := Grant{Models: allIDs, BudgetPolicy: "downgrade"}
	f := Features{PromptTokensEst: 200}
	b := Budget{RemainingMicros: singleW(t, all, "mockllm/cheap-mini", f)} // 只放得下 cheap-mini
	p := Prepare(all, g, f, settings, b)
	if p.Rejection != nil {
		t.Fatalf("feasibility precheck should pass when one candidate fits: %v", p.Rejection)
	}
	cands, _ := p.Plan(models.TierStrong, g)
	if got := modelIDs(cands); !slices.Equal(got, []string{"mockllm/strong-pro", "mockllm/std-plus", "mockllm/cheap-mini", "mockllm/cheap-plus"}) {
		t.Fatalf("candidate order = %v, want [strong, std, cheap cheapest-first]", got)
	}
	byModel := map[string]Candidate{}
	for _, c := range cands {
		byModel[c.Model] = c
	}
	if fb := byModel["mockllm/cheap-mini"].Fallbacks(); len(fb) != 0 {
		t.Fatalf("cheapest candidate must not fall back to anything pricier: %v", fb)
	}
	if fb := byModel["mockllm/cheap-plus"].Fallbacks(); !slices.Equal(fb, []string{"mockllm/cheap-mini"}) {
		t.Fatalf("cheap-plus fallbacks = %v", fb)
	}
	if fb := byModel["mockllm/strong-pro"].Fallbacks(); !slices.Equal(fb, []string{"mockllm/std-plus", "mockllm/cheap-mini"}) {
		t.Fatalf("strong fallbacks = %v (at most N=2, never pricier)", fb)
	}
	for _, c := range cands {
		primary := chainCost(c.Chain[0], f.PromptTokensEst)
		for _, a := range c.Chain[1:] {
			if chainCost(a, f.PromptTokensEst) > primary {
				t.Errorf("%s: fallback %s is pricier than the primary", c.Model, a.Model)
			}
		}
		if len(c.Chain)-1 > settings.MaxFallbacks {
			t.Errorf("%s: %d fallbacks exceeds N", c.Model, len(c.Chain)-1)
		}
	}
}

func chainCost(a ChainAttempt, prompt int64) pricing.Pico {
	return a.Price.Cost(prompt, a.MaxOutputTokens)
}

func TestReserveIncludesFallbackInputCost(t *testing.T) {
	all := registry(t)
	g := Grant{Models: allIDs, BudgetPolicy: "downgrade"}
	f := Features{PromptTokensEst: 500}
	p := Prepare(all, g, f, settings, unlimited)
	cands, _ := p.Plan(models.TierStrong, g)
	strong := cands[0]
	var bounds []pricing.AttemptBound
	for _, a := range strong.Chain {
		bounds = append(bounds, pricing.AttemptBound{Price: a.Price, MaxOutputTokens: a.MaxOutputTokens})
	}
	want := pricing.ReserveMicros(f.PromptTokensEst, bounds, settings.TailAllowanceTokens)
	if strong.ReserveMicros != want {
		t.Fatalf("W = %d, want %d", strong.ReserveMicros, want)
	}
	if alone := singleW(t, all, "mockllm/strong-pro", f); strong.ReserveMicros <= alone {
		t.Fatalf("W %d must exceed the single-attempt worst case %d when fallbacks exist", strong.ReserveMicros, alone)
	}
}

func TestRejectPolicyKeepsOnlyDesiredTier(t *testing.T) {
	all := registry(t)
	g := Grant{Models: allIDs, BudgetPolicy: "reject"}
	p := Prepare(all, g, Features{PromptTokensEst: 100}, settings, unlimited)
	cands, ex := p.Plan(models.TierStd, g)
	if got := modelIDs(cands); !slices.Equal(got, []string{"mockllm/std-plus"}) {
		t.Fatalf("reject policy candidates = %v", got)
	}
	if r := excludedReason(ex, "mockllm/cheap-mini"); r != "budget/budget_policy_reject" {
		t.Fatalf("cheap exclusion under reject policy = %q", r)
	}
	if r := excludedReason(ex, "mockllm/strong-pro"); r != "cost_ceiling/above_desired_tier" {
		t.Fatalf("strong exclusion = %q", r)
	}
}

func TestExplicitModelRules(t *testing.T) {
	all := registry(t)
	g := Grant{Models: []string{"mockllm/cheap-mini", "mockllm/std-plus"}, BudgetPolicy: "downgrade"}
	f := Features{PromptTokensEst: 100}

	c, rej := PlanExplicit(all, "mockllm/std-plus", g, f, settings, unlimited)
	if rej != nil || c.Model != "mockllm/std-plus" || len(c.Chain) != 1 {
		t.Fatalf("explicit = %+v %v, want std-plus without fallbacks", c, rej)
	}
	if _, rej := PlanExplicit(all, "mockllm/strong-pro", g, f, settings, unlimited); rej == nil || rej.Code != CodeModelNotPermitted || rej.Status != 403 {
		t.Fatalf("unpermitted explicit model: %v", rej)
	}
	if _, rej := PlanExplicit(all, "mockllm/nope", g, f, settings, unlimited); rej == nil || rej.Code != CodeModelNotPermitted {
		t.Fatalf("unknown explicit model: %v", rej)
	}
	w := singleW(t, all, "mockllm/std-plus", f)
	_, rej = PlanExplicit(all, "mockllm/std-plus", g, f, settings, Budget{RemainingMicros: w - 1})
	if rej == nil || rej.Code != CodeBudgetInsufficient || rej.Status != 402 || rej.RequiredMicros != w || rej.RemainingMicros != w-1 {
		t.Fatalf("explicit over budget must be refused, never substituted: %+v", rej)
	}
	// 同时违反权限与能力：报告权限错误。
	_, rej = PlanExplicit(all, "mockllm/strong-pro", g, Features{PromptTokensEst: 200_000}, settings, unlimited)
	if rej == nil || rej.Category != CategoryPermission {
		t.Fatalf("permission must take precedence over capability: %v", rej)
	}
	// 权限允许但能力不满足。
	_, rej = PlanExplicit(all, "mockllm/cheap-mini", g, Features{PromptTokensEst: 100, NeedsTools: true}, settings, unlimited)
	if rej == nil || rej.Code != CodeNoCapableModel || rej.Subcode != SubTools {
		t.Fatalf("explicit model without tools: %v", rej)
	}
}

func TestFeasibilityPrecheckRejectsBeforeStrategy(t *testing.T) {
	all := registry(t)
	f := Features{PromptTokensEst: 100}
	if p := Prepare(all, Grant{Models: nil, BudgetPolicy: "downgrade"}, f, settings, unlimited); p.Rejection == nil || p.Rejection.Code != CodeModelNotPermitted {
		t.Fatalf("empty scope: %v", p.Rejection)
	}
	g := Grant{Models: allIDs, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, f, settings, Budget{RemainingMicros: 0})
	if p.Rejection == nil || p.Rejection.Code != CodeBudgetInsufficient || p.Rejection.RequiredMicros != singleW(t, all, "mockllm/cheap-mini", f) {
		t.Fatalf("no candidate fits: %+v", p.Rejection)
	}
	p = Prepare(all, Grant{Models: []string{"mockllm/cheap-mini"}, BudgetPolicy: "downgrade"}, Features{PromptTokensEst: 100, NeedsVision: true}, settings, unlimited)
	if p.Rejection == nil || p.Rejection.Code != CodeNoCapableModel {
		t.Fatalf("no capable model: %v", p.Rejection)
	}
	// 请求的输出上限超过所有模型的上限。
	big := Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 50_000, TailAllowanceTokens: 512}
	p = Prepare(all, g, Features{PromptTokensEst: 100, ClientMaxOutput: 40_000}, big, unlimited)
	if p.Rejection == nil || p.Rejection.Code != CodeNoCapableModel || p.Rejection.Subcode != SubOutput {
		t.Fatalf("output cap above every model: %+v", p.Rejection)
	}
	// 同时有权限与能力问题时：只要有权限允许的模型，就按能力报告。
	p = Prepare(all, Grant{Models: []string{"mockllm/cheap-mini"}, BudgetPolicy: "downgrade"}, Features{PromptTokensEst: 100, NeedsTools: true}, settings, unlimited)
	if p.Rejection == nil || p.Rejection.Category != CategoryCapability {
		t.Fatalf("permitted-but-incapable scope: %v", p.Rejection)
	}
}

func TestEffectiveOutputFloorAndDeterministicTies(t *testing.T) {
	all := registry(t)
	g := Grant{Models: allIDs, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 10, ClientMaxOutput: 5}, settings, unlimited)
	cands, _ := p.Plan(models.TierCheap, g)
	if cands[0].Chain[0].MaxOutputTokens != MinOutputTokens {
		t.Fatalf("effective output = %d, want floor %d", cands[0].Chain[0].MaxOutputTokens, MinOutputTokens)
	}
	twins := append(registry(t), models.Model{ID: "mockllm/a-twin", Provider: "mockllm", Name: "a-twin", Tier: models.TierCheap,
		Price: all[0].Price, ContextWindow: 16000, MaxOutputTokens: 4096, Supports: all[0].Supports})
	g2 := Grant{Models: append(slices.Clone(allIDs), "mockllm/a-twin"), BudgetPolicy: "downgrade"}
	p = Prepare(twins, g2, Features{PromptTokensEst: 10}, settings, unlimited)
	cands, _ = p.Plan(models.TierCheap, g2)
	if got := modelIDs(cands)[:2]; !slices.Equal(got, []string{"mockllm/a-twin", "mockllm/cheap-mini"}) {
		t.Fatalf("equal-price tie must break by id: %v", got)
	}
}

// ---- 能力下限（计划 2026-11-27-002 U1） ----

var floorOn = func() Settings { s := settings; s.CapabilityFloor = true; return s }()

// floorScope 与 AE1 一致：便宜档只有不支持工具的 cheap-mini。
var floorScope = []string{"mockllm/cheap-mini", "mockllm/std-plus", "mockllm/strong-pro"}

func TestCapabilityFloorRaisesToLowestServableTier(t *testing.T) { // AE1
	all := registry(t)
	g := Grant{Models: floorScope, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, floorOn, unlimited)
	eff, fl := p.EffectiveTier(models.TierCheap)
	if eff != models.TierStd || fl == nil || fl.FromTier != models.TierCheap || fl.ToTier != models.TierStd ||
		!slices.Equal(fl.Capabilities, []string{"capability/tools"}) {
		t.Fatalf("effective=%s floor=%+v, want std with cheap->std [capability/tools]", eff, fl)
	}
	cands, ex := p.Plan(eff, g)
	if got := modelIDs(cands); !slices.Equal(got, []string{"mockllm/std-plus"}) {
		t.Fatalf("candidates = %v, want only std-plus", got)
	}
	if r := excludedReason(ex, "mockllm/strong-pro"); r != "cost_ceiling/above_desired_tier" {
		t.Fatalf("strong-pro must stay excluded above the floor tier, got %q", r)
	}
}

func TestCapabilityFloorSkipsTiersUntilOneCanServe(t *testing.T) {
	// 只有强档支持图片：从便宜档直接提到强档，记录的能力只含期望档位及以下的排除原因。
	all := registry(t)
	g := Grant{Models: allIDs, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsVision: true}, floorOn, unlimited)
	eff, fl := p.EffectiveTier(models.TierCheap)
	if eff != models.TierStrong || fl == nil || fl.ToTier != models.TierStrong || !slices.Equal(fl.Capabilities, []string{"capability/vision"}) {
		t.Fatalf("effective=%s floor=%+v", eff, fl)
	}
}

func TestCapabilityFloorNotNeededWhenPrepareRejects(t *testing.T) { // AE2
	all := registry(t)
	g := Grant{Models: []string{"mockllm/cheap-mini"}, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, floorOn, unlimited)
	if p.Rejection == nil || p.Rejection.Code != CodeNoCapableModel {
		t.Fatalf("rejection = %+v, want no_capable_model", p.Rejection)
	}
	if eff, fl := p.EffectiveTier(models.TierCheap); eff != models.TierCheap || fl != nil {
		t.Fatalf("a rejected request must not get a floor: %s %+v", eff, fl)
	}
}

func TestCapabilityFloorKeepsDowngradeWhenALowerTierCanServe(t *testing.T) { // AE3
	all := registry(t)
	g := Grant{Models: []string{"mockllm/cheap-plus", "mockllm/strong-pro"}, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, floorOn, unlimited)
	eff, fl := p.EffectiveTier(models.TierStd)
	if eff != models.TierStd || fl != nil {
		t.Fatalf("effective=%s floor=%+v, want std and no floor", eff, fl)
	}
	cands, _ := p.Plan(eff, g)
	if got := modelIDs(cands); !slices.Equal(got, []string{"mockllm/cheap-plus"}) {
		t.Fatalf("candidates = %v, want the cheaper capable model (downgrade)", got)
	}
}

func TestCapabilityFloorOffKeepsRejecting(t *testing.T) { // AE5
	all := registry(t)
	g := Grant{Models: floorScope, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, settings, unlimited)
	eff, fl := p.EffectiveTier(models.TierCheap)
	if eff != models.TierCheap || fl != nil {
		t.Fatalf("floor off: effective=%s floor=%+v", eff, fl)
	}
	if cands, _ := p.Plan(eff, g); len(cands) != 0 {
		t.Fatalf("floor off must keep the empty plan, got %v", modelIDs(cands))
	}
}

func TestCapabilityFloorCoversTiersWithoutScopedModels(t *testing.T) { // AE7
	all := registry(t)
	g := Grant{Models: []string{"mockllm/std-plus", "mockllm/strong-pro"}, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100}, floorOn, unlimited)
	eff, fl := p.EffectiveTier(models.TierCheap)
	if eff != models.TierStd || fl == nil || fl.FromTier != models.TierCheap || fl.Capabilities == nil || len(fl.Capabilities) != 0 {
		t.Fatalf("effective=%s floor=%+v, want std with an empty (non-nil) capability list", eff, fl)
	}
}

func TestCapabilityFloorIgnoresUnknownTier(t *testing.T) {
	all := registry(t)
	g := Grant{Models: floorScope, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, floorOn, unlimited)
	if eff, fl := p.EffectiveTier(models.Tier("bogus")); eff != models.Tier("bogus") || fl != nil {
		t.Fatalf("an unknown tier must pass through untouched: %s %+v", eff, fl)
	}
}

func TestCapabilityFloorNeverTriggersForStrong(t *testing.T) {
	all := registry(t)
	g := Grant{Models: allIDs, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsVision: true}, floorOn, unlimited)
	if eff, fl := p.EffectiveTier(models.TierStrong); eff != models.TierStrong || fl != nil {
		t.Fatalf("effective=%s floor=%+v", eff, fl)
	}
}

func TestCapabilityFloorUnderRejectPolicy(t *testing.T) {
	all := registry(t)
	// 便宜档没有可服务的模型：提到标准档后，reject 策略只保留生效档位。
	g := Grant{Models: floorScope, BudgetPolicy: "reject"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, floorOn, unlimited)
	eff, fl := p.EffectiveTier(models.TierCheap)
	if eff != models.TierStd || fl == nil {
		t.Fatalf("effective=%s floor=%+v", eff, fl)
	}
	if cands, _ := p.Plan(eff, g); !slices.Equal(modelIDs(cands), []string{"mockllm/std-plus"}) {
		t.Fatalf("reject policy after floor: %v", modelIDs(cands))
	}
	// 更低档位有可服务的模型、只是被 reject 策略排除：不触发下限（KTD2），沿用空候选。
	g = Grant{Models: []string{"mockllm/cheap-plus", "mockllm/strong-pro"}, BudgetPolicy: "reject"}
	p = Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, floorOn, unlimited)
	eff, fl = p.EffectiveTier(models.TierStd)
	if eff != models.TierStd || fl != nil {
		t.Fatalf("effective=%s floor=%+v, want no floor", eff, fl)
	}
	cands, ex := p.Plan(eff, g)
	if len(cands) != 0 || excludedReason(ex, "mockllm/cheap-plus") != "budget/budget_policy_reject" {
		t.Fatalf("candidates=%v exclusions=%+v", modelIDs(cands), ex)
	}
}

func TestCapabilityFloorFallbacksStayWithinRules(t *testing.T) {
	all := append(registry(t), models.Model{ID: "mockllm/std-lite", Provider: "mockllm", Name: "std-lite", Tier: models.TierStd,
		Price: cheapPlusPrice(t), ContextWindow: 64000, MaxOutputTokens: 8192, Supports: models.Supports{Stream: true, Tools: true, JSON: true}})
	g := Grant{Models: append(slices.Clone(floorScope), "mockllm/std-lite"), BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true}, floorOn, unlimited)
	eff, _ := p.EffectiveTier(models.TierCheap)
	cands, _ := p.Plan(eff, g)
	if got := modelIDs(cands); !slices.Equal(got, []string{"mockllm/std-lite", "mockllm/std-plus"}) {
		t.Fatalf("candidates = %v", got)
	}
	if fb := cands[0].Fallbacks(); len(fb) != 0 {
		t.Fatalf("the cheapest candidate must not get a pricier fallback: %v", fb)
	}
	if fb := cands[1].Fallbacks(); !slices.Equal(fb, []string{"mockllm/std-lite"}) {
		t.Fatalf("std-plus fallbacks = %v, want only the cheaper capable std-lite (never cheap-mini)", fb)
	}
}

// cheapPlusPrice 返回 cheap-plus 的价格，用作一个比 std-plus 便宜的标准档模型的价格。
func cheapPlusPrice(t *testing.T) pricing.Price {
	t.Helper()
	for _, m := range registry(t) {
		if m.ID == "mockllm/cheap-plus" {
			return m.Price
		}
	}
	t.Fatal("cheap-plus missing")
	return pricing.Price{}
}

func TestCapabilityFloorForContextWindow(t *testing.T) {
	all := registry(t)
	g := Grant{Models: floorScope, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 20_000}, floorOn, unlimited)
	eff, fl := p.EffectiveTier(models.TierCheap)
	if eff != models.TierStd || fl == nil || !slices.Equal(fl.Capabilities, []string{"capability/context"}) {
		t.Fatalf("effective=%s floor=%+v", eff, fl)
	}
}

func TestCapabilityFloorRecordsOnlyReasonsAtOrBelowTheDesiredTier(t *testing.T) {
	// 工具加图片：cheap-mini 因工具被排除，std-plus 因图片被排除，只有 strong-pro 可服务。
	// 记录的触发能力只含期望档位（便宜档）及以下的原因；标准档的排除原因留在排除列表里。
	all := registry(t)
	g := Grant{Models: floorScope, BudgetPolicy: "downgrade"}
	p := Prepare(all, g, Features{PromptTokensEst: 100, NeedsTools: true, NeedsVision: true}, floorOn, unlimited)
	eff, fl := p.EffectiveTier(models.TierCheap)
	if eff != models.TierStrong || fl == nil || !slices.Equal(fl.Capabilities, []string{"capability/tools"}) {
		t.Fatalf("effective=%s floor=%+v", eff, fl)
	}
	if r := excludedReason(p.Excluded, "mockllm/std-plus"); r != "capability/vision" {
		t.Fatalf("std-plus exclusion = %q", r)
	}
}
