package bifrostboot

import (
	"context"
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
	bifrostserver "github.com/maximhq/bifrost/transports/v2/bifrost-http/server"

	"jevrouting/internal/models"
)

// SelfCheckReport 是安全配置自检结果（KTD11）。
type SelfCheckReport struct {
	Problems []string
}

// OK 报告是否没有问题。
func (r SelfCheckReport) OK() bool { return len(r.Problems) == 0 }

// SelfCheck 读回 Bootstrap 后实际生效的配置，核对安全关键开关；配置被手工改动或上游行为变化时能被发现。
func SelfCheck(ctx context.Context, s *bifrostserver.BifrostHTTPServer, reg *models.Registry) SelfCheckReport {
	var r SelfCheckReport
	bad := func(format string, args ...any) { r.Problems = append(r.Problems, fmt.Sprintf(format, args...)) }

	if s.Config == nil || s.Config.ClientConfig == nil {
		bad("bifrost client config is not loaded")
		return r
	}
	cc := s.Config.ClientConfig
	if !cc.EnforceAuthOnInference {
		bad("enforce_auth_on_inference must be true")
	}
	if !cc.DisableContentLogging {
		bad("disable_content_logging must be true (KTD20)")
	}
	if cc.AllowDirectKeys {
		bad("allow_direct_keys must be false (KTD21)")
	}
	if cc.AllowPerRequestContentStorageOverride {
		bad("allow_per_request_content_storage_override must be false (KTD20)")
	}
	if cc.AllowPerRequestRawOverride {
		bad("allow_per_request_raw_override must be false (KTD21)")
	}

	if s.Config.ConfigStore == nil {
		bad("bifrost config store is not available")
	} else if auth, err := s.Config.ConfigStore.GetAuthConfig(ctx); err != nil {
		bad("read bifrost auth config: %v", err)
	} else if auth == nil || !auth.IsEnabled {
		bad("bifrost dashboard/admin authentication must be enabled")
	}

	for _, p := range reg.Providers() {
		pc, ok := s.Config.Providers[schemas.ModelProvider(p.Name)]
		if !ok {
			bad("provider %s from the model registry is not loaded by bifrost", p.Name)
			continue
		}
		if pc.NetworkConfig == nil || pc.NetworkConfig.MaxRetries != 0 {
			bad("provider %s must have max_retries=0 (KTD5)", p.Name)
		}
	}
	return r
}
