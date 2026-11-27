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
	if len(cfg.Departments) != 2 || len(cfg.Principals) != 7 {
		t.Errorf("departments=%d principals=%d", len(cfg.Departments), len(cfg.Principals))
	}
	if p, ok := cfg.Principal("bob"); !ok || p.Role != RoleManager || p.Department != "platform" {
		t.Errorf("bob = %+v", p)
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
principals:
  - id: alice
    role: engineer
    department: platform
`

func TestConfigValidationRejectsBadInput(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr []string
	}{
		{"unknown top-level key", base + "surprise: 1\n", []string{"surprise"}},
		{"unknown nested key", base + "policy:\n  max_fallback: 1\n", []string{"max_fallback"}},
		{"principal with unknown department", base + "  - id: bob\n    role: manager\n    department: ghost\n",
			[]string{"bob", "ghost"}},
		{"invalid role", base + "  - id: eve\n    role: hacker\n", []string{"eve", "hacker"}},
		{"engineer without department", base + "  - id: zed\n    role: engineer\n", []string{"zed", "department"}},
		{"duplicate principal", base + "  - id: alice\n    role: ops\n", []string{"duplicate", "alice"}},
		{"principal id unusable as env var suffix", base + "  - id: Bad-Id\n    role: ops\n", []string{"Bad-Id"}},
		{"duplicate department", strings.Replace(base, "principals:", "  - id: platform\n    name: again\nprincipals:", 1),
			[]string{"duplicate", "platform"}},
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
