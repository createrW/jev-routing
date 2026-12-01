package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jevrouting/internal/testutil"
)

func TestLoadRealVerifyExampleConfigAndRoundtripOverlay(t *testing.T) {
	examplePath := filepath.Join(testutil.RepoRoot(), "config", "real-verify.example.yaml")
	rv, err := LoadRealVerify(examplePath)
	if err != nil {
		t.Fatalf("LoadRealVerify(%s): %v", examplePath, err)
	}
	if rv.AuthorizeRealSpend {
		t.Fatal("example config must default authorize_real_spend to false")
	}
	if rv.BudgetUSD != 0.10 || rv.MaxTokens != 64 {
		t.Fatalf("unexpected defaults: budget=%v max_tokens=%d", rv.BudgetUSD, rv.MaxTokens)
	}

	// 叠加启用 Jev 实网 + 私网白名单后，序列化并重新被 config.Load 严格解码必须通过。
	rv.Jev.Enabled = true
	rv.Jev.APIKey = "ts-test-dummy-key-for-unit-test"
	rv.Gateway.AllowedPrivateCIDRs = []string{"127.0.0.1/32", "192.168.1.0/24"}

	base, err := Load(filepath.Join(testutil.RepoRoot(), "config", "jev.example.yaml"))
	if err != nil {
		t.Fatalf("load jev.example.yaml: %v", err)
	}
	overlaid, err := ApplyRealVerifyOverlay(base, rv)
	if err != nil {
		t.Fatalf("ApplyRealVerifyOverlay: %v", err)
	}
	if overlaid.Jev.Mode != "real" || !overlaid.Jev.SendContent {
		t.Fatalf("expected jev mode=real & send_content=true, got %+v", overlaid.Jev)
	}
	if len(overlaid.Security.AllowedPrivateCIDRs) != 2 {
		t.Fatalf("allowed_private_cidrs = %v", overlaid.Security.AllowedPrivateCIDRs)
	}
}

func TestLoadRealVerifyRejectsOAuthTokensAndExcessSpend(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "reject_oauth_token",
			yaml: "anthropic:\n  enabled: true\n  api_key: \"sk-ant-oat01-demo\"\n",
			want: "OAuth",
		},
		{
			name: "reject_budget_above_cap",
			yaml: "budget_usd: 1.5\n",
			want: "budget_usd",
		},
		{
			name: "reject_max_tokens_above_cap",
			yaml: "max_tokens: 512\n",
			want: "max_tokens",
		},
		{
			name: "reject_unknown_field",
			yaml: "unknown_top_key: 1\n",
			want: "field unknown_top_key not found",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "rv.yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadRealVerify(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}
