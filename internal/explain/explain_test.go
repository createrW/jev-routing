package explain

import (
	"strings"
	"testing"
	"time"
	"unicode"
)

func TestEveryOutcomeGetsACategoryAndText(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC) // 上海 11-28 00:00
	cases := []struct {
		name     string
		f        Facts
		category string
		contains []string
	}{
		{"quota exhausted", Facts{Decision: "rejected", RejectCode: "daily_quota_exhausted", ResetAt: reset, Location: shanghai},
			CategoryQuotaExhausted, []string{"11-28 00:00", "Asia/Shanghai", "提额"}},
		{"quota exhausted without reset time", Facts{Decision: "rejected", RejectCode: "daily_quota_exhausted"}, CategoryQuotaExhausted, []string{"提额"}},
		{"budget", Facts{Decision: "rejected", RejectCode: "budget_insufficient"}, CategoryBudget, []string{"预算"}},
		{"model not permitted", Facts{Decision: "rejected", RejectCode: "model_not_permitted"}, CategoryModelNotAllowed, []string{"model=auto"}},
		{"revoked", Facts{Decision: "rejected", RejectCode: "key_revoked"}, CategoryKeyInvalid, []string{"我的 AI"}},
		{"expired", Facts{Decision: "rejected", RejectCode: "key_expired"}, CategoryKeyInvalid, nil},
		{"invalid key", Facts{Decision: "rejected", RejectCode: "invalid_api_key"}, CategoryKeyInvalid, nil},
		{"rate limited", Facts{Decision: "rejected", RejectCode: "rate_limited"}, CategoryRateLimited, nil},
		{"no daily quota", Facts{Decision: "rejected", RejectCode: "no_daily_quota"}, CategoryOtherRejected, []string{"部门"}},
		{"no capable model", Facts{Decision: "rejected", RejectCode: "no_capable_model"}, CategoryOtherRejected, []string{"工具"}},
		{"invalid request", Facts{Decision: "rejected", RejectCode: "invalid_request"}, CategoryOtherRejected, nil},
		{"busy", Facts{Decision: "rejected", RejectCode: "gateway_draining"}, CategoryOtherRejected, []string{"稍后"}},
		{"unknown reject code", Facts{Decision: "rejected", RejectCode: "something_new"}, CategoryOtherRejected, []string{"something_new"}},
		{"usage unknown", Facts{Decision: "admitted", SettlementState: "usage_unknown"}, CategoryUsageUnknown, []string{"核对"}},
		{"provisional", Facts{Decision: "admitted", SettlementState: "provisional", ServedModel: "m"}, CategoryUsageUnknown, nil},
		{"upstream failed", Facts{Decision: "admitted", TargetModel: "a", AttemptsCount: 3, SettlementState: "released"}, CategoryUpstreamFailed,
			[]string{"没有收费"}},
		{"served by fallback", Facts{Decision: "admitted", TargetModel: "mockllm/std-plus", ServedModel: "mockllm/cheap-mini", AttemptsCount: 2,
			SettlementState: "settled"}, CategoryServedByFallback, []string{"mockllm/std-plus", "mockllm/cheap-mini"}},
		{"jev fallback", Facts{Decision: "admitted", TargetModel: "m", ServedModel: "m", AttemptsCount: 1, SettlementState: "settled",
			RouteSource: "static_fallback"}, CategoryJevFallback, []string{"静态规则"}},
		{"normal with cost", Facts{Decision: "admitted", TargetModel: "m", ServedModel: "m", AttemptsCount: 1, SettlementState: "settled",
			CostMicros: 1_234_567}, CategoryNormal, []string{"$1.23"}},
		{"still held", Facts{Decision: "admitted", TargetModel: "m", SettlementState: "held"}, CategoryNormal, nil},
	}
	for _, c := range cases {
		e := Request(c.f)
		if e.Category != c.category {
			t.Errorf("%s: category %s, want %s", c.name, e.Category, c.category)
		}
		if e.Title == "" || e.Text == "" || e.Title != CategoryTitles[e.Category] {
			t.Errorf("%s: explanation = %+v", c.name, e)
		}
		for _, want := range c.contains {
			if !strings.Contains(e.Text, want) {
				t.Errorf("%s: text %q does not mention %q", c.name, e.Text, want)
			}
		}
		if e.Anomalous() != (c.category != CategoryNormal) {
			t.Errorf("%s: anomalous = %v", c.name, e.Anomalous())
		}
	}
}

func TestEveryCategoryHasATitle(t *testing.T) {
	for _, c := range append(append([]string(nil), Categories...), CategoryNormal) {
		if CategoryTitles[c] == "" {
			t.Errorf("category %s has no title", c)
		}
	}
}

func TestUSD(t *testing.T) {
	for micros, want := range map[int64]string{0: "$0.00", 25_000_000: "$25.00", 1_234_567: "$1.23", 8: "$0.000008", 9_999: "$0.009999", -5: "$-0.000005"} {
		if got := USD(micros); got != want {
			t.Errorf("USD(%d) = %s, want %s", micros, got, want)
		}
	}
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func TestRequestLangEnglish(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	inputs := []Facts{
		{Decision: "rejected", RejectCode: "daily_quota_exhausted", ResetAt: reset, Location: la},
		{Decision: "rejected", RejectCode: "budget_insufficient"},
		{Decision: "rejected", RejectCode: "model_not_permitted"},
		{Decision: "rejected", RejectCode: "key_revoked"},
		{Decision: "rejected", RejectCode: "rate_limited"},
		{Decision: "rejected", RejectCode: "no_capable_model"},
		{Decision: "admitted", SettlementState: "usage_unknown"},
		{Decision: "admitted", TargetModel: "a", AttemptsCount: 2, SettlementState: "released"},
		{Decision: "admitted", TargetModel: "mockllm/std-plus", ServedModel: "mockllm/cheap-mini", AttemptsCount: 2, SettlementState: "settled"},
		{Decision: "admitted", TargetModel: "m", ServedModel: "m", AttemptsCount: 1, SettlementState: "settled", RouteSource: "static_fallback"},
		{Decision: "admitted", TargetModel: "m", ServedModel: "m", AttemptsCount: 1, SettlementState: "settled", CostMicros: 1234567},
	}
	titles := CategoryTitlesFor("en-US")
	if len(titles) != len(CategoryTitles) {
		t.Fatalf("CategoryTitlesFor(en) length %d != %d", len(titles), len(CategoryTitles))
	}
	for _, c := range inputs {
		got := RequestLang(c, "en-US")
		if got.Title == "" || got.Text == "" || got.Title != titles[got.Category] {
			t.Fatalf("unexpected english explanation for %+v: %+v", c, got)
		}
		if containsHan(got.Title) || containsHan(got.Text) {
			t.Fatalf("english explanation contains Han characters: %+v", got)
		}
	}
}
