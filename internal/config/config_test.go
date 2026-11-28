package config

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func examplePath(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "config", "jev.example.yaml")
}

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load(examplePath(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Departments) != 2 || len(cfg.Principals) != 11 {
		t.Errorf("departments=%d principals=%d", len(cfg.Departments), len(cfg.Principals))
	}
	if p, ok := cfg.Principal("bob"); !ok || p.Role != RoleDeptHead || p.Department != "platform" || p.Team != "" {
		t.Errorf("bob = %+v", p)
	}
	if p, ok := cfg.Principal("erin"); !ok || p.Role != RoleTeamLead || p.Team != "platform-infra" {
		t.Errorf("erin = %+v", p)
	}
	if p, ok := cfg.Principal("grace"); !ok || p.Role != RoleExecutive || p.IsAIUser() {
		t.Errorf("grace = %+v, want an executive who is not an AI user", p)
	}
	roles := map[Role]int{}
	for _, p := range cfg.Principals {
		roles[p.Role]++
	}
	for r := range validRoles {
		if roles[r] == 0 {
			t.Errorf("the example config has no principal with role %s", r)
		}
	}
	if len(cfg.Departments[0].Teams) != 1 || cfg.Departments[0].Teams[0].ID != "platform-infra" {
		t.Errorf("platform teams = %+v", cfg.Departments[0].Teams)
	}
	if cfg.Location().String() != "Asia/Shanghai" || cfg.Quota.DailyBaseMicroUSD != 25_000_000 {
		t.Errorf("timezone %s, daily base %d", cfg.Location(), cfg.Quota.DailyBaseMicroUSD)
	}
	if cfg.Approvals.NewKeyLevels != 1 || cfg.Approvals.MaxPendingPerPrincipal != 5 || len(cfg.Approvals.QuotaIncreaseLevels) != 3 {
		t.Errorf("approvals = %+v", cfg.Approvals)
	}
	if cfg.Jev.Deadline.D() != 800*time.Millisecond || cfg.Jev.ProbabilityThreshold != 0.6 {
		t.Errorf("jev = %+v", cfg.Jev)
	}
	if cfg.Reconcile.GracePeriod.D() != 10*time.Minute || cfg.Reconcile.TailAllowanceTokens != 512 {
		t.Errorf("reconcile = %+v", cfg.Reconcile)
	}
	if len(cfg.Router.StaticRules) != 4 || cfg.Router.StaticRules[0].HasTools == nil {
		t.Errorf("static rules = %+v", cfg.Router.StaticRules)
	}
}

func TestMinimalConfigGetsDefaults(t *testing.T) {
	cfg, err := Parse([]byte("departments: []\nprincipals: []\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Policy.MaxFallbacks != 2 || cfg.Jev.Mode != "mock" || cfg.Jev.TaskTierMap["coding"] != "std" {
		t.Errorf("defaults not applied: %+v", cfg)
	}
	if !cfg.Policy.CapabilityFloor {
		t.Errorf("policy.capability_floor must default to true")
	}
	if cfg.Location().String() != "Asia/Shanghai" || cfg.Quota.DailyBaseMicroUSD != 25_000_000 || cfg.Quota.MaxRaiseDays != 30 ||
		cfg.Provisioning.DefaultKeyValidity.D() != 365*24*time.Hour || cfg.Support.MessageRetentionDays != 90 {
		t.Errorf("new defaults not applied: org %+v quota %+v provisioning %+v support %+v", cfg.Org, cfg.Quota, cfg.Provisioning, cfg.Support)
	}
}

func TestQuotaIncreaseLevelsFollowTheThresholds(t *testing.T) {
	cfg, err := Parse([]byte("departments: []\nprincipals: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	for amount, want := range map[int64]int{0: 1, 100_000_000: 1, 100_000_001: 2, 500_000_000: 2, 500_000_001: 3, 1 << 50: 3} {
		if got := cfg.QuotaIncreaseLevels(amount); got != want {
			t.Errorf("QuotaIncreaseLevels(%d) = %d, want %d", amount, got, want)
		}
	}
}

func TestTimezoneComesFromConfigAndIsEmbedded(t *testing.T) {
	cfg, err := Parse([]byte("org:\n  timezone: UTC\ndepartments: []\nprincipals: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Location() != time.UTC && cfg.Location().String() != "UTC" {
		t.Errorf("location = %s, want UTC", cfg.Location())
	}
	// 同一时刻在两个时区落在不同日期（企业时区决定“哪一天”）。
	at := time.Date(2026, 11, 27, 17, 30, 0, 0, time.UTC)
	sh, _ := Parse([]byte("departments: []\nprincipals: []\n"))
	if d1, d2 := at.In(cfg.Location()).Format(time.DateOnly), at.In(sh.Location()).Format(time.DateOnly); d1 != "2026-11-27" || d2 != "2026-11-28" {
		t.Errorf("UTC day %s, Shanghai day %s", d1, d2)
	}
}

func TestCapabilityFloorSwitch(t *testing.T) {
	cfg, err := Parse([]byte("departments: []\nprincipals: []\npolicy:\n  capability_floor: false\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Policy.CapabilityFloor {
		t.Errorf("explicit false must turn the capability floor off")
	}
	if _, err := Parse([]byte("departments: []\nprincipals: []\npolicy:\n  capability_floor: sometimes\n")); err == nil {
		t.Errorf("a non-boolean capability_floor must be rejected")
	}
	ex, err := Load(examplePath(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !ex.Policy.CapabilityFloor {
		t.Errorf("the example config must keep the capability floor on")
	}
}

// secretKeyRe 匹配疑似凭证的键名；*_tokens 这类计数字段不匹配。
var secretKeyRe = regexp.MustCompile(`(^|_)(token|secret|password|api_key|apikey|credential)$`)

func walkKeys(n *yaml.Node, visit func(key string)) {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			visit(n.Content[i].Value)
			walkKeys(n.Content[i+1], visit)
		}
		return
	}
	for _, c := range n.Content {
		walkKeys(c, visit)
	}
}

func TestExampleConfigContainsNoTokenFields(t *testing.T) {
	data, err := os.ReadFile(examplePath(t))
	if err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	walkKeys(&root, func(key string) {
		if secretKeyRe.MatchString(strings.ToLower(key)) {
			t.Errorf("example config contains credential-like key %q", key)
		}
	})
	if strings.Contains(string(data), "JEV_TOKEN_ALICE=") {
		t.Error("example config must not embed generated tokens")
	}
}

const base = `
departments:
  - id: platform
    name: 平台
    teams:
      - id: infra
      - id: web
  - id: research
    teams:
      - id: nlp
principals:
  - id: alice
    role: employee
    department: platform
    team: infra
`

func TestConfigValidationRejectsBadInput(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr []string
	}{
		{"unknown top-level key", base + "surprise: 1\n", []string{"surprise"}},
		{"unknown nested key", base + "policy:\n  max_fallback: 1\n", []string{"max_fallback"}},
		{"principal with unknown department", base + "  - id: bob\n    role: dept_head\n    department: ghost\n",
			[]string{"bob", "ghost"}},
		{"invalid role", base + "  - id: eve\n    role: hacker\n", []string{"eve", "hacker"}},
		{"legacy role engineer", base + "  - id: zed\n    role: engineer\n    department: platform\n", []string{"zed", "renamed", "employee"}},
		{"legacy role manager", base + "  - id: zed\n    role: manager\n    department: platform\n", []string{"renamed", "dept_head"}},
		{"legacy role ops", base + "  - id: zed\n    role: ops\n", []string{"renamed", "ai_admin"}},
		{"employee without department", base + "  - id: zed\n    role: employee\n", []string{"zed", "department"}},
		{"team lead without team", base + "  - id: zed\n    role: team_lead\n    department: platform\n", []string{"zed", "team_lead requires a team"}},
		{"dept head in a team", base + "  - id: zed\n    role: dept_head\n    department: platform\n    team: infra\n", []string{"zed", "dept_head must not belong to a team"}},
		{"executive with department", base + "  - id: zed\n    role: executive\n    department: platform\n", []string{"zed", "executive must not belong"}},
		{"team of another department", base + "  - id: zed\n    role: employee\n    department: research\n    team: infra\n", []string{"zed", "infra", "platform"}},
		{"unknown team", base + "  - id: zed\n    role: employee\n    department: platform\n    team: ghost\n", []string{"zed", "unknown team"}},
		{"team without department", base + "  - id: zed\n    role: finance\n    team: infra\n", []string{"zed", "requires a department"}},
		{"duplicate team across departments", strings.Replace(base, "      - id: nlp", "      - id: infra", 1), []string{"duplicate team id infra"}},
		{"duplicate principal", base + "  - id: alice\n    role: ai_admin\n", []string{"duplicate", "alice"}},
		{"principal id unusable as env var suffix", base + "  - id: Bad-Id\n    role: ai_admin\n", []string{"Bad-Id"}},
		{"duplicate department", strings.Replace(base, "principals:", "  - id: platform\n    name: again\nprincipals:", 1),
			[]string{"duplicate", "platform"}},
		{"invalid timezone", base + "org:\n  timezone: Mars/Olympus\n", []string{"org.timezone", "Mars/Olympus"}},
		{"empty timezone", base + "org:\n  timezone: \"\"\n", []string{"org.timezone"}},
		{"zero daily quota", base + "quota:\n  daily_base_micro_usd: 0\n", []string{"daily_base_micro_usd"}},
		{"huge daily quota", base + "quota:\n  daily_base_micro_usd: 9000000000000000\n", []string{"daily_base_micro_usd"}},
		{"negative extra", base + "quota:\n  max_extra_per_day_micro_usd: -1\n", []string{"max_extra_per_day_micro_usd"}},
		{"raise days out of range", base + "quota:\n  max_raise_days: 0\n", []string{"max_raise_days"}},
		{"thresholds not increasing", base + "approvals:\n  quota_increase_levels:\n    - up_to_micro_usd: 500\n      levels: 1\n    - up_to_micro_usd: 100\n      levels: 2\n    - levels: 3\n",
			[]string{"quota_increase_levels[1]", "strictly increasing"}},
		{"levels decreasing", base + "approvals:\n  quota_increase_levels:\n    - up_to_micro_usd: 100\n      levels: 2\n    - levels: 1\n",
			[]string{"quota_increase_levels[1]", "must not decrease"}},
		{"last threshold capped", base + "approvals:\n  quota_increase_levels:\n    - up_to_micro_usd: 100\n      levels: 1\n",
			[]string{"last threshold"}},
		{"levels out of range", base + "approvals:\n  quota_increase_levels:\n    - levels: 4\n", []string{"levels must be within [1,3]"}},
		{"new key levels zero", base + "approvals:\n  new_key_levels: 0\n", []string{"new_key_levels"}},
		{"pending limit zero", base + "approvals:\n  max_pending_per_principal: 0\n", []string{"max_pending_per_principal"}},
		{"zero key validity", base + "provisioning:\n  default_key_validity: 0s\n", []string{"default_key_validity"}},
		{"bad provisioning policy", base + "provisioning:\n  default_budget_policy: maybe\n", []string{"provisioning.default_budget_policy"}},
		{"duplicate default model", base + "provisioning:\n  default_models: [a, a]\n", []string{"default_models"}},
		{"support retention zero", base + "support:\n  message_retention_days: 0\n", []string{"message_retention_days"}},
		{"probability threshold NaN", base + "jev:\n  probability_threshold: .nan\n", []string{"probability_threshold"}},
		{"in-flight limit too large", base + "policy:\n  max_in_flight_per_grant: 1000000\n", []string{"max_in_flight_per_grant"}},
		{"grant budget too large", base + "policy:\n  max_grant_budget_micro_usd: 9000000000000000\n", []string{"max_grant_budget_micro_usd"}},
		{"department budget too large", strings.Replace(base, "    name: 平台\n", "    name: 平台\n    budget_limit_micro_usd: 9000000000000000\n", 1), []string{"budget_limit_micro_usd"}},
		{"jev deadline too long", base + "jev:\n  deadline: 2h\n", []string{"jev.deadline"}},
		{"sweep interval too long", base + "reconcile:\n  sweep_interval: 48h\n", []string{"sweep_interval"}},
		{"invalid budget policy", base + "policy:\n  default_budget_policy: maybe\n", []string{"default_budget_policy"}},
		{"negative fallbacks", base + "policy:\n  max_fallbacks: -1\n", []string{"max_fallbacks"}},
		{"invalid strategy", base + "router:\n  default_strategy: magic\n", []string{"default_strategy", "magic"}},
		{"static rule with invalid tier", base + "router:\n  static_rules:\n    - name: r\n      has_tools: true\n      tier: gold\n",
			[]string{"static_rules[0]", "gold"}},
		{"static rule without condition", base + "router:\n  static_rules:\n    - name: r\n      tier: std\n",
			[]string{"static_rules[0]", "condition"}},
		{"invalid jev mode", base + "jev:\n  mode: maybe\n", []string{"jev.mode"}},
		{"probability threshold out of range", base + "jev:\n  probability_threshold: 1.5\n", []string{"probability_threshold"}},
		{"task map with invalid tier", base + "jev:\n  task_tier_map:\n    coding: gold\n", []string{"task_tier_map", "coding", "gold"}},
		{"task map with unknown task", base + "jev:\n  task_tier_map:\n    poetry: cheap\n", []string{"task_tier_map", "poetry"}},
		{"bad duration", base + "reconcile:\n  grace_period: soon\n", []string{"soon"}},
		{"zero duration", base + "reconcile:\n  grace_period: 0s\n", []string{"grace_period"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.yaml))
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, want := range c.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}
