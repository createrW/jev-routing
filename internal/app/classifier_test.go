package app

import (
	"io"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/testutil"
)

// TestRealJevRequiresKeyAndExplicitSendContent 验证 KTD8 的外发控制：缺少 API key 或 send_content=false 时不启用真实 Jev。
func TestRealJevRequiresKeyAndExplicitSendContent(t *testing.T) {
	logger := testutil.NewLogger(io.Discard, schemas.LogLevelError)
	for _, c := range []struct {
		name    string
		key     string
		send    bool
		enabled bool
	}{
		{"no key, no send_content", "", false, false},
		{"key without send_content", "jev-key", false, false},
		{"send_content without key", "", true, false},
		{"key and send_content", "jev-key", true, true},
	} {
		cfg := config.Defaults()
		cfg.Jev.Mode, cfg.Jev.SendContent = "real", c.send
		cls, err := classifier(&cfg, Options{Logger: logger, Getenv: func(n string) string {
			if n == EnvJevAPIKey {
				return c.key
			}
			return ""
		}})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if (cls != nil) != c.enabled {
			t.Fatalf("%s: real Jev enabled = %v, want %v", c.name, cls != nil, c.enabled)
		}
		if c.enabled {
			if _, ok := cls.(*jev.Guarded); !ok {
				t.Fatalf("%s: real classifier must be wrapped by the breaker/concurrency guard: %T", c.name, cls)
			}
		}
	}
	cfg := config.Defaults()
	cfg.Jev.Mode = "off"
	if cls, err := classifier(&cfg, Options{Logger: logger, Getenv: func(string) string { return "" }}); err != nil || cls != nil {
		t.Fatalf("off: %v %v", cls, err)
	}
}
