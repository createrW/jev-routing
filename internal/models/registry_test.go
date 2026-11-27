package models

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", rel)
}

func envOf(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestRepoRegistryLoadsMockModelsAndGatesRealProviders(t *testing.T) {
	reg, err := Load(repoFile(t, "config/models.yaml"), envOf(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	ids := []string{}
	for _, m := range reg.Models() {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "mockllm/cheap-mini,mockllm/std-plus,mockllm/strong-pro" {
		t.Errorf("enabled models = %v", ids)
	}
	if d := reg.Disabled(); len(d) != 1 || d[0] != "openai/gpt-4o-mini" {
		t.Errorf("disabled = %v, want [openai/gpt-4o-mini]", d)
	}
	m, ok := reg.Get("mockllm/cheap-mini")
	if !ok || m.Tier != TierCheap || m.Provider != "mockllm" || m.Name != "cheap-mini" ||
		m.Price.InputMicroUSDPerMTok != 100_000 || m.ContextWindow != 16_000 || m.Supports.Tools {
		t.Errorf("cheap-mini = %+v", m)
	}
	provs := reg.Providers()
	if len(provs) != 1 || provs[0].Name != "mockllm" || provs[0].CustomBaseProvider != "openai" || !provs[0].Keyless {
		t.Errorf("providers = %+v", provs)
	}

	reg, err = Load(repoFile(t, "config/models.yaml"), envOf(map[string]string{"OPENAI_API_KEY": "sk-test"}))
	if err != nil {
		t.Fatalf("Load with OPENAI_API_KEY: %v", err)
	}
	if _, ok := reg.Get("openai/gpt-4o-mini"); !ok {
		t.Error("openai/gpt-4o-mini should be enabled when OPENAI_API_KEY is set")
	}
	if len(reg.Providers()) != 2 {
		t.Errorf("providers = %+v", reg.Providers())
	}
}

const validProviders = `
providers:
  - name: mockllm
    custom_base_provider: openai
    base_url: http://127.0.0.1:18080
    keyless: true
`

const validModel = `
  - id: mockllm/a
    tier: cheap
    input_micro_usd_per_mtok: 100
    output_micro_usd_per_mtok: 200
    context_window: 1000
    max_output_tokens: 100
`

func TestRegistryValidationReportsSpecificErrors(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr []string
	}{
		{
			name: "missing input price",
			yaml: validProviders + `
models:
  - id: mockllm/a
    tier: cheap
    output_micro_usd_per_mtok: 200
    context_window: 1000
    max_output_tokens: 100
`,
			wantErr: []string{"mockllm/a", "input_micro_usd_per_mtok"},
		},
		{
			name: "zero output price",
			yaml: validProviders + `
models:
  - id: mockllm/a
    tier: cheap
    input_micro_usd_per_mtok: 100
    output_micro_usd_per_mtok: 0
    context_window: 1000
    max_output_tokens: 100
`,
			wantErr: []string{"mockllm/a", "output_micro_usd_per_mtok"},
		},
		{
			name:    "invalid tier",
			yaml:    validProviders + "models:\n" + strings.Replace(validModel, "tier: cheap", "tier: premium", 1),
			wantErr: []string{"mockllm/a", "premium"},
		},
		{
			name:    "duplicate id",
			yaml:    validProviders + "models:\n" + validModel + validModel,
			wantErr: []string{"duplicate", "mockllm/a"},
		},
		{
			name:    "context window smaller than max output",
			yaml:    validProviders + "models:\n" + strings.Replace(validModel, "context_window: 1000", "context_window: 50", 1),
			wantErr: []string{"mockllm/a", "context_window", "max_output_tokens"},
		},
		{
			name:    "undeclared provider",
			yaml:    validProviders + "models:\n" + strings.Replace(validModel, "mockllm/a", "ghost/a", 1),
			wantErr: []string{"ghost/a", "provider"},
		},
		{
			name:    "id without provider prefix",
			yaml:    validProviders + "models:\n" + strings.Replace(validModel, "mockllm/a", "plain", 1),
			wantErr: []string{"plain", "provider/model"},
		},
		{
			name:    "unknown key",
			yaml:    validProviders + "models:\n" + validModel + "    surprise: 1\n",
			wantErr: []string{"surprise"},
		},
		{
			name: "custom provider without base_url",
			yaml: `
providers:
  - name: mockllm
    custom_base_provider: openai
    keyless: true
models:
` + validModel,
			wantErr: []string{"mockllm", "base_url"},
		},
		{
			name: "provider without key_env or keyless",
			yaml: `
providers:
  - name: mockllm
    custom_base_provider: openai
    base_url: http://127.0.0.1:1
models:
` + validModel,
			wantErr: []string{"mockllm", "key_env"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.yaml), envOf(nil))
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

func TestRegistryRejectsWhenNothingIsEnabled(t *testing.T) {
	y := `
providers:
  - name: openai
    key_env: OPENAI_API_KEY
models:
  - id: openai/x
    tier: cheap
    input_micro_usd_per_mtok: 1
    output_micro_usd_per_mtok: 1
    context_window: 10
    max_output_tokens: 5
`
	if _, err := Parse([]byte(y), envOf(nil)); err == nil || !strings.Contains(err.Error(), "no routable model") {
		t.Fatalf("err = %v, want no routable model", err)
	}
}

func TestTierRankAndParse(t *testing.T) {
	if TierCheap.Rank() != 0 || TierStd.Rank() != 1 || TierStrong.Rank() != 2 || Tier("x").Rank() != -1 {
		t.Error("unexpected tier ranks")
	}
	if _, err := ParseTier("premium"); err == nil {
		t.Error("ParseTier should reject unknown tiers")
	}
}
