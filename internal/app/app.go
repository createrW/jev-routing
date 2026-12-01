// Package app 按 KTD23 的顺序装配 jevgw（L1）：配置与模型注册表 → jev.db（迁移、目录同步）→ principal token →
// Jev 分类器与路由器 → 账本 → 网关插件 → 机器人 → 控制面 → 嵌入式 Bifrost。cmd/jevgw 与端到端测试共用这份装配。
//
// 启动时在监听之前执行只涉及数据库的启动清扫（KTD23）；监听器就绪后启动机器人（outbox、到期与漂移清扫）与周期对账。
// 关闭顺序（U19）：收到信号即 draining（新推理请求 503）并停止后台任务 → 上游停止 HTTP 服务并关闭 Bifrost client →
// 在上限时间内按已收集的证据结算剩余请求 → 最后关闭 store。未能结算的留给下次启动的清扫器。
// 上游没有按期停完或再次收到信号时走兜底路径（见 Run）：不等上游，先结算再关闭 store，此时请求处理可能还在进行。
package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/approval"
	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/byok"
	"jevrouting/internal/config"
	"jevrouting/internal/controlplane"
	"jevrouting/internal/devstatus"
	"jevrouting/internal/gateway"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/robot"
	"jevrouting/internal/router"
	"jevrouting/internal/ssrf"
	"jevrouting/internal/store"
	"jevrouting/internal/support"
)

// EnvJevAPIKey 是真实 Jev（jev.mode=real）的 API key 环境变量。
const EnvJevAPIKey = "JEV_TYPESAFE_API_KEY"

// Options 配置一次装配。
type Options struct {
	AppDir     string // Bifrost app-dir（必填）
	DBPath     string // jev.db 路径（必填）
	ListenHost string
	ListenPort int
	ModelsPath string
	ConfigPath string
	Version    string
	Logger     schemas.Logger
	DevMode    bool
	Getenv     func(string) string
	// BaseURLOverrides 按 provider 名覆盖 base_url（测试用随机端口的 mockllm）。
	BaseURLOverrides map[string]string
	// RobotInterval 是机器人 outbox 的轮询间隔。
	RobotInterval time.Duration
	// EvalReportPath 是开发者看板展示的路由评测报告（jevctl eval 的 report.json）。
	EvalReportPath string
}

// App 是装配好的 jevgw。
type App struct {
	Gateway    *bifrostboot.Gateway
	Store      *store.Store
	Ledger     *ledger.Ledger
	Robot      *robot.Robot
	Reconciler *reconcile.Reconciler
	Plugin     *gateway.Plugin
	Byok       *byok.Gateway
	Control    *controlplane.Server
	Config     *config.Config
	Registry   *models.Registry
	// DevStatus 是开发者看板（问答机器人在启动时注册它的意图评测结果）。
	DevStatus *devstatus.Overview
	// Support 是问答机器人与转人工。
	Support *support.Service

	opts    Options
	cancel  context.CancelFunc
	bgWG    sync.WaitGroup
	closeMu sync.Mutex
	closed  bool
}

// Build 执行装配；返回的 App 尚未监听，调用 Run（生产）或 Serve（测试）。
func Build(ctx context.Context, o Options) (*App, error) {
	if o.AppDir == "" || o.DBPath == "" {
		return nil, errors.New("app: AppDir and DBPath are required")
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.RobotInterval <= 0 {
		o.RobotInterval = 2 * time.Second
	}
	if o.Logger == nil {
		return nil, errors.New("app: Logger is required")
	}
	reg, err := models.Load(o.ModelsPath, o.Getenv)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(o.ConfigPath)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, o.DBPath, store.Options{})
	if err != nil {
		return nil, err
	}
	a := &App{Store: st, Config: cfg, Registry: reg, opts: o}
	ok := false
	defer func() {
		if !ok {
			// 启动中途失败：关闭已经启动的组件（嵌入式 Bifrost 在 Boot 时就启动了后台任务），再关闭 store 与实例锁（KTD15）。
			if a.Gateway != nil {
				sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = a.Gateway.Shutdown(sctx)
				cancel()
			}
			a.close()
		}
	}()
	defaultModels, err := resolveDefaultModels(cfg, reg)
	if err != nil {
		return nil, err
	}
	sync, err := syncDirectory(ctx, st, cfg)
	if err != nil {
		return nil, err
	}
	if len(sync.Changed)+len(sync.Removed) > 0 {
		o.Logger.Info("directory sync: %d principal(s) added or changed, %d removed", len(sync.Changed), len(sync.Removed))
	}
	deptLimits := map[string]*int64{}
	for _, d := range cfg.Departments {
		deptLimits[d.ID] = d.BudgetLimitMicroUSD
	}
	warnings, err := ledger.New(st, nil).SyncDepartmentAccounts(ctx, deptLimits)
	if err != nil {
		return nil, err
	}
	for _, w := range warnings {
		o.Logger.Warn("%s", w)
	}
	tokens, missing, err := controlplane.LoadTokens(cfg.Principals, o.Getenv)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		o.Logger.Warn("principals without a token cannot log in to the control plane: %v", missing)
	}
	cls, err := classifier(cfg, o)
	if err != nil {
		return nil, err
	}
	a.Ledger = ledger.New(st, nil).WithQuota(ledger.QuotaConfig{DailyBaseMicros: cfg.Quota.DailyBaseMicroUSD,
		MaxExtraPerDayMicros: cfg.Quota.MaxExtraPerDayMicroUSD, Location: cfg.Location()})
	a.Plugin = gateway.New(gateway.Deps{
		Store: st, Ledger: a.Ledger, Registry: reg, Router: router.New(cls, cfg.Router, cfg.Jev),
		Policy: policy.Settings{MaxFallbacks: cfg.Policy.MaxFallbacks, DefaultMaxOutputTokens: int64(cfg.Policy.DefaultMaxOutputTokens),
			TailAllowanceTokens: cfg.Reconcile.TailAllowanceTokens, CapabilityFloor: cfg.Policy.CapabilityFloor},
		DefaultStrategy: router.Strategy(cfg.Router.DefaultStrategy), DevMode: o.DevMode, Logger: o.Logger,
		MaxInFlightPerGrant: cfg.Policy.MaxInFlightPerGrant,
		// 与清扫阈值使用同一组上限（不含宽限期）：超过它仍未终态的 attempt 不可能还在正常进行。
		StreamFinalizeMaxWait: max(cfg.Reconcile.ProviderRequestTimeout.D(), cfg.Reconcile.StreamIdleTimeout.D(), cfg.Reconcile.MaxStreamDuration.D()),
	})
	adminUser, adminPass := o.Getenv(bifrostboot.EnvAdminUser), o.Getenv(bifrostboot.EnvAdminPassword)
	if adminUser == "" || adminPass == "" {
		return nil, fmt.Errorf("%s and %s are required (scripts/dev/up.sh writes them to .devenv/run/secrets.env)",
			bifrostboot.EnvAdminUser, bifrostboot.EnvAdminPassword)
	}
	admin := bifrostadmin.New(a.loopbackURL(), adminUser, adminPass)
	// 默认 Key 与申请所得的 Key 不设上限，Bifrost 侧的熔断按天重置：3 × (基础额度 + 单日增加额上限) + 余量，
	// 因为 Bifrost 的重置时刻与企业日界不对齐（计划 003 的 KTD5）。
	const breakerHeadroom = 1_000_000
	a.Robot = robot.New(st, admin, nil, robot.Config{
		BreakerHeadroomMicros: breakerHeadroom,
		DailyBreakerMicros:    3*(cfg.Quota.DailyBaseMicroUSD+cfg.Quota.MaxExtraPerDayMicroUSD) + breakerHeadroom,
		Provision: robot.ProvisionConfig{DefaultModels: defaultModels, DefaultValidity: cfg.Provisioning.DefaultKeyValidity.D(),
			BudgetPolicy: cfg.Provisioning.DefaultBudgetPolicy},
	}, o.Logger)
	rc := cfg.Reconcile
	grace := rc.GracePeriod.D()
	a.Reconciler = reconcile.New(st, a.Ledger, admin, nil, reconcile.Config{Grace: grace,
		SweepThreshold: max(rc.ProviderRequestTimeout.D(), rc.StreamIdleTimeout.D(), rc.MaxStreamDuration.D()) + grace},
		a.isRequestActive, o.Logger)
	approvals := approval.New(st, a.Ledger, approval.Config{
		QuotaLevels: cfg.QuotaIncreaseLevels, NewKeyLevels: cfg.Approvals.NewKeyLevels, MaxPending: cfg.Approvals.MaxPendingPerPrincipal,
		MaxRaiseDays: cfg.Quota.MaxRaiseDays, MaxExtraPerDayMicros: cfg.Quota.MaxExtraPerDayMicroUSD,
		ModelEnabled: func(id string) bool { _, ok := reg.Get(id); return ok }, DevMode: o.DevMode,
	})
	a.DevStatus = devstatus.New(a.devSources(cls, tokens, len(missing), adminUser != "" && adminPass != "", defaultModels))
	// 问答机器人（计划 003 的 KTD12）：规则识别意图、用系统数据作答；启动时用内嵌数据集评测意图识别并登记到开发者看板。
	raise := make([]support.LevelThreshold, 0, len(cfg.Approvals.QuotaIncreaseLevels))
	for _, th := range cfg.Approvals.QuotaIncreaseLevels {
		raise = append(raise, support.LevelThreshold{UpToMicros: th.UpToMicroUSD, Levels: th.Levels})
	}
	a.Support = support.NewService(st, support.NewAnswerer(support.AnswererConfig{Store: st, Ledger: a.Ledger, Approvals: approvals,
		Registry: reg, Location: cfg.Location(), RaiseLevels: raise, MaxRaiseDays: cfg.Quota.MaxRaiseDays}), 20, nil)
	intentEval := support.EvaluateEmbedded()
	a.DevStatus.Register("support_intents", func() any { return intentEval })
	if intentEval.Status != "ok" || intentEval.Accuracy < 0.9 || intentEval.HandoffMissed > 0 {
		o.Logger.Warn("support intent evaluation below the bar: status=%s accuracy=%.2f handoff_missed=%d", intentEval.Status, intentEval.Accuracy, intentEval.HandoffMissed)
	}
	allowedPrivate, err := ssrf.ParseCIDRs(cfg.Security.AllowedPrivateCIDRs)
	if err != nil {
		return nil, fmt.Errorf("security.allowed_private_cidrs: %w", err)
	}
	byokMasterKey, byokKeyID, err := byok.LoadMasterKey(o.Getenv)
	if err != nil {
		return nil, err
	}
	allowPrivateHTTP := len(allowedPrivate) > 0
	byokSvc := byok.NewService(byok.ServiceConfig{
		Store:                      st,
		MasterKey:                  byokMasterKey,
		KeyID:                      byokKeyID,
		AllowedPrivate:             allowedPrivate,
		AllowHTTPForAllowedPrivate: allowPrivateHTTP,
	})
	byokPol := policy.Settings{MaxFallbacks: cfg.Policy.MaxFallbacks, DefaultMaxOutputTokens: int64(cfg.Policy.DefaultMaxOutputTokens),
		TailAllowanceTokens: cfg.Reconcile.TailAllowanceTokens, CapabilityFloor: cfg.Policy.CapabilityFloor}
	a.Byok = byok.NewGateway(byok.GatewayDeps{
		Service:                    byokSvc,
		Store:                      st,
		Ledger:                     a.Ledger,
		Router:                     router.New(cls, cfg.Router, cfg.Jev),
		Policy:                     byokPol,
		DefaultStrategy:            router.Strategy(cfg.Router.DefaultStrategy),
		Tokens:                     tokens,
		DevMode:                    o.DevMode,
		Logger:                     o.Logger,
		Reconcile:                  cfg.Reconcile,
		AllowedPrivate:             allowedPrivate,
		AllowHTTPForAllowedPrivate: allowPrivateHTTP,
		MaxInFlightPerConn:         cfg.Policy.MaxInFlightPerGrant,
	})
	a.Control = controlplane.New(controlplane.Deps{Store: st, Ledger: a.Ledger, Registry: reg, Robot: a.Robot, Reconciler: a.Reconciler,
		Approvals: approvals, Policy: cfg.Policy, Tokens: tokens, Byok: byokSvc, Canceller: a.Byok, DevMode: o.DevMode, Location: cfg.Location(), Logger: o.Logger,
		DevStatus: a.DevStatus, Support: a.Support})
	a.Gateway, err = bifrostboot.Boot(ctx, bifrostboot.BootOptions{
		Registry: reg,
		Config: bifrostboot.Options{AppDir: o.AppDir, ListenHost: o.ListenHost, ListenPort: o.ListenPort,
			BaseURLOverrides: o.BaseURLOverrides, ProviderRequestTimeout: cfg.Reconcile.ProviderRequestTimeout.D(),
			StreamIdleTimeout: cfg.Reconcile.StreamIdleTimeout.D()},
		Version: o.Version, Logger: o.Logger, DevMode: o.DevMode, JevHandler: a.Control, ByokHandler: a.Byok.HandleFastHTTP, Ready: a.ready,
		Plugins: []bifrostboot.Plugin{{Plugin: a.Plugin, Placement: schemas.PluginPlacementPreBuiltin, Order: 0}},
	})
	if err != nil {
		return nil, err
	}
	// 启动清扫只访问数据库（KTD23）：过期 grant 标为 expired 并排入停用任务；held 预留按 KTD6 的启动规则判定。
	if n, err := a.Robot.ExpireGrants(ctx); err != nil {
		return nil, fmt.Errorf("startup expiry sweep: %w", err)
	} else if n > 0 {
		o.Logger.Info("startup expiry sweep: %d grants expired", n)
	}
	// 自动开通与回收只写数据库（签发由机器人的后台循环完成）：离开组织、被停用或换部门的人的 Key 在服务开始前就被撤销，
	// 新加入的人在服务开始后几秒内拿到默认 Key（计划 003 的 KTD5、AE6）。
	if rep, err := a.Robot.Provision(ctx); err != nil {
		return nil, fmt.Errorf("startup provisioning: %w", err)
	} else if len(rep.Issued)+len(rep.Revoked) > 0 {
		o.Logger.Info("startup provisioning: %d default key(s) queued, %d key(s) revoked", len(rep.Issued), len(rep.Revoked))
	}
	// 只涉及账本的启动清扫：此时还没有在途请求，所有 held 预留都来自上一个进程。
	rep, err := a.Reconciler.StartupSweep(ctx)
	if err != nil {
		return nil, fmt.Errorf("startup sweep: %w", err)
	}
	if rep.SweptReleased+rep.SweptUnknown > 0 {
		o.Logger.Warn("startup sweep: %d held reservations released (no attempts), %d moved to usage_unknown", rep.SweptReleased, rep.SweptUnknown)
	}
	ok = true
	return a, nil
}

// isRequestActive 汇总 Bifrost 插件与 BYOK 网关的在途请求状态，避免长流式请求被后台清扫器误回收。
func (a *App) isRequestActive(reqID string) bool {
	if a.Plugin != nil && a.Plugin.Manager().Active(reqID) {
		return true
	}
	return a.Byok != nil && a.Byok.IsInFlight(reqID)
}

// ready 是就绪检查（/jev/readyz，计划 003 的 KTD15）：数据库可读、机器人循环最近在运行、对账器已启动。
func (a *App) ready(ctx context.Context) (bool, map[string]string) {
	checks := map[string]string{"database": "ok", "robot": "ok", "reconciler": "ok"}
	ok := true
	pctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var one int
	if err := a.Store.R.QueryRowContext(pctx, `SELECT 1`).Scan(&one); err != nil {
		checks["database"], ok = "unreadable", false
	}
	interval := a.opts.RobotInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	if last := a.Robot.LastLoop(); !a.Robot.Running() || last.IsZero() || time.Since(last) > max(30*time.Second, 10*interval) {
		checks["robot"], ok = "not running", false
	}
	if !a.Reconciler.Running() {
		checks["reconciler"], ok = "not running", false
	}
	return ok, checks
}

// devSources 组装开发者看板的数据来源：只含开关、计数、地址与“是否已配置”，不含任何凭据（KTD11）。
func (a *App) devSources(cls jev.Classifier, tokens *controlplane.Tokens, missingTokens int, adminConfigured bool, defaultModels []string) devstatus.Sources {
	o, cfg := a.opts, a.Config
	var jevGuard func() jev.GuardSnapshot
	if g, ok := cls.(*jev.Guarded); ok {
		jevGuard = g.Snapshot
	}
	jevMode, jevHost := cfg.Jev.Mode, ""
	switch {
	case cls == nil:
		jevMode = "off"
	case cfg.Jev.Mode == "real":
		if u, err := url.Parse(cfg.Jev.BaseURL); err == nil {
			jevHost = u.Host
		}
	default:
		jevHost = "in-process mock"
	}
	providers := map[string]string{}
	for _, p := range a.Registry.Providers() {
		base := p.BaseURL
		if v, ok := o.BaseURLOverrides[p.Name]; ok {
			base = v
		}
		if u, err := url.Parse(base); err == nil && u.Host != "" {
			providers[p.Name] = u.Scheme + "://" + u.Host
		} else {
			providers[p.Name] = "default"
		}
	}
	allowed := []string{"127.0.0.1", "localhost", "::1"}
	if !isLoopbackHost(o.ListenHost) && o.ListenHost != "" {
		allowed = append(allowed, o.ListenHost)
	}
	levels := make([]map[string]any, 0, len(cfg.Approvals.QuotaIncreaseLevels))
	for _, th := range cfg.Approvals.QuotaIncreaseLevels {
		levels = append(levels, map[string]any{"up_to_micro_usd": th.UpToMicroUSD, "levels": th.Levels})
	}
	rc := cfg.Reconcile
	settings := map[string]any{
		"timezone": cfg.Org.Timezone,
		"router":   map[string]any{"default_strategy": cfg.Router.DefaultStrategy, "static_default_tier": cfg.Router.StaticDefaultTier, "static_rules": len(cfg.Router.StaticRules)},
		"jev": map[string]any{"mode": jevMode, "deadline": cfg.Jev.Deadline.D().String(), "probability_threshold": cfg.Jev.ProbabilityThreshold,
			"max_state_chars": cfg.Jev.MaxStateChars, "send_content": cfg.Jev.SendContent, "complexity_strong_threshold": cfg.Jev.ComplexityStrongThreshold,
			"max_concurrency": cfg.Jev.MaxConcurrency, "breaker_failure_threshold": cfg.Jev.Breaker.FailureThreshold, "breaker_cooldown": cfg.Jev.Breaker.Cooldown.D().String()},
		"policy": map[string]any{"max_fallbacks": cfg.Policy.MaxFallbacks, "default_max_output_tokens": cfg.Policy.DefaultMaxOutputTokens,
			"max_in_flight_per_grant": cfg.Policy.MaxInFlightPerGrant, "capability_floor": cfg.Policy.CapabilityFloor},
		"quota": map[string]any{"daily_base_micro_usd": cfg.Quota.DailyBaseMicroUSD, "max_extra_per_day_micro_usd": cfg.Quota.MaxExtraPerDayMicroUSD,
			"max_raise_days": cfg.Quota.MaxRaiseDays},
		"approvals": map[string]any{"quota_increase_levels": levels, "new_key_levels": cfg.Approvals.NewKeyLevels,
			"max_pending_per_principal": cfg.Approvals.MaxPendingPerPrincipal},
		"provisioning": map[string]any{"default_key_validity": cfg.Provisioning.DefaultKeyValidity.D().String(), "default_models": defaultModels,
			"default_budget_policy": cfg.Provisioning.DefaultBudgetPolicy},
		"reconcile": map[string]any{"grace_period": rc.GracePeriod.D().String(), "sweep_interval": rc.SweepInterval.D().String(),
			"provider_request_timeout": rc.ProviderRequestTimeout.D().String(), "stream_idle_timeout": rc.StreamIdleTimeout.D().String()},
		"support": map[string]any{"message_retention_days": cfg.Support.MessageRetentionDays},
	}
	return devstatus.Sources{
		Version: o.Version, StartedAt: time.Now(), Listen: net.JoinHostPort(o.ListenHost, strconv.Itoa(o.ListenPort)),
		Loopback: isLoopbackHost(o.ListenHost), DevMode: o.DevMode, Providers: providers, JevMode: jevMode, JevBaseHost: jevHost,
		JevGuard: jevGuard, InFlight: a.Plugin.Manager().Stats, PerKeyLimit: cfg.Policy.MaxInFlightPerGrant,
		Robot: a.Robot.Status, Reconciler: a.Reconciler.Last, Store: a.Store, Registry: a.Registry, Settings: settings,
		Security: devstatus.Security{DevMode: o.DevMode, ListenLoopback: isLoopbackHost(o.ListenHost), TLS: false, AllowedHosts: allowed,
			ConsoleCSP: true, TokensLoaded: tokens.Count(), TokensMissing: missingTokens, AdminCredentialConfigured: adminConfigured,
			EncryptionKeyConfigured: o.Getenv(bifrostboot.EnvEncryptionKey) != "", JevAPIKeyConfigured: o.Getenv(EnvJevAPIKey) != "",
			JevSendContent: cfg.Jev.SendContent},
		EvalReportPath: o.EvalReportPath,
	}
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// resolveDefaultModels 返回默认 Key 的模型范围：配置为空时取注册表中全部启用的模型；列出的模型必须已启用。
func resolveDefaultModels(cfg *config.Config, reg *models.Registry) ([]string, error) {
	if len(cfg.Provisioning.DefaultModels) == 0 {
		var all []string
		for _, m := range reg.Models() {
			all = append(all, m.ID)
		}
		if len(all) == 0 {
			return nil, fmt.Errorf("provisioning: the model registry has no enabled model for default keys")
		}
		return all, nil
	}
	for _, id := range cfg.Provisioning.DefaultModels {
		if _, ok := reg.Get(id); !ok {
			return nil, fmt.Errorf("provisioning.default_models: %q is not an enabled model in the registry", id)
		}
	}
	return append([]string(nil), cfg.Provisioning.DefaultModels...), nil
}

// syncDirectory 把配置中的部门、团队与人员同步进数据库（目录变化写审计，计划 003 的 KTD14）。
func syncDirectory(ctx context.Context, st *store.Store, cfg *config.Config) (store.SyncResult, error) {
	depts := make([]store.Department, 0, len(cfg.Departments))
	var teams []store.Team
	for _, d := range cfg.Departments {
		depts = append(depts, store.Department{ID: d.ID, Name: d.Name})
		for _, t := range d.Teams {
			teams = append(teams, store.Team{ID: t.ID, DepartmentID: d.ID, Name: t.Name})
		}
	}
	principals := make([]store.Principal, 0, len(cfg.Principals))
	for _, p := range cfg.Principals {
		principals = append(principals, store.Principal{ID: p.ID, Name: p.Name, Role: string(p.Role), DepartmentID: p.Department, TeamID: p.Team})
	}
	return st.SyncDirectory(ctx, depts, teams, principals)
}

// classifier 按 jev.mode 构造分类器；off 返回无类型的 nil（路由器据此回退到静态规则）。
//
// 外发控制（KTD8）：真实 Jev 必须同时满足 JEV_TYPESAFE_API_KEY 与显式的 jev.send_content=true，缺一则退化为
// 静态规则并告警；启用时打印横幅，说明最后一条 user 消息（截断到 max_state_chars，经凭证特征预过滤）会发往哪个主机。
func classifier(cfg *config.Config, o Options) (jev.Classifier, error) {
	switch cfg.Jev.Mode {
	case "mock":
		return guard(cfg, jev.NewMock(cfg.Jev.MaxStateChars)), nil
	case "real":
		key := o.Getenv(EnvJevAPIKey)
		if key == "" || !cfg.Jev.SendContent {
			o.Logger.Warn("jev.mode=real needs both %s and jev.send_content=true; Jev is disabled and auto requests use static rules (route_source=static_fallback)",
				EnvJevAPIKey)
			return nil, nil
		}
		o.Logger.Warn("REAL JEV ENABLED: the last user message of each auto request (up to %d characters, after the credential prefilter) is sent to %s",
			cfg.Jev.MaxStateChars, cfg.Jev.BaseURL)
		h, err := jev.NewHTTP(jev.HTTPConfig{BaseURL: cfg.Jev.BaseURL, APIKey: key, Model: cfg.Jev.Model, Deadline: cfg.Jev.Deadline.D(),
			MaxStateChars: cfg.Jev.MaxStateChars, DevMode: o.DevMode, HostAllowlist: cfg.Jev.HostAllowlist, UserAgent: "jevgw/" + o.Version})
		if err != nil {
			return nil, err
		}
		return guard(cfg, h), nil
	case "off":
		return nil, nil
	default:
		return nil, fmt.Errorf("unknown jev.mode %q", cfg.Jev.Mode)
	}
}

// guard 在分类器外层加熔断与并发上限（KTD8，U8 加固）。
func guard(cfg *config.Config, c jev.Classifier) jev.Classifier {
	return jev.NewGuarded(c, cfg.Jev.Breaker.FailureThreshold, cfg.Jev.Breaker.Cooldown.D(), cfg.Jev.MaxConcurrency, nil)
}

// loopbackURL 是机器人与对账器调用 Bifrost admin REST 的本机地址：优先回环；只绑定在具体非回环地址上时用该地址。
func (a *App) loopbackURL() string {
	host := "127.0.0.1"
	switch lh := a.opts.ListenHost; {
	case lh == "::1" || lh == "::":
		host = "::1"
	case lh == "" || lh == "localhost":
	default:
		// 只绑定在具体非回环地址上的监听器，回环连不上，必须用该地址回连；通配地址仍走回环。
		if ip := net.ParseIP(lh); ip == nil || (!ip.IsUnspecified() && !ip.IsLoopback()) {
			host = lh
		}
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(a.opts.ListenPort))
}

// startBackground 在监听器就绪（/jev/healthz 返回 200）后启动机器人 outbox 循环（KTD23）。
func (a *App) startBackground() {
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		if !waitReady(ctx, a.loopbackURL()+"/jev/healthz") {
			if ctx.Err() == nil {
				a.opts.Logger.Error("gateway did not become ready; background tasks are not running")
			}
			return
		}
		a.bgWG.Add(1)
		go func() {
			defer a.bgWG.Done()
			a.Reconciler.Run(ctx, a.Config.Reconcile.SweepInterval.D())
		}()
		a.bgWG.Add(1)
		go func() {
			defer a.bgWG.Done()
			a.purgeSupport(ctx)
		}()
		a.Robot.Run(ctx, a.opts.RobotInterval)
	}()
}

// purgeSupport 按配置的保留天数删除过期的问答消息：启动时一次，之后每小时一次（计划 003 的 KTD12）。
func (a *App) purgeSupport(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := a.Support.Purge(ctx, a.Config.Support.MessageRetentionDays); err != nil && ctx.Err() == nil {
			a.opts.Logger.Warn("purge support messages: %v", err)
		} else if n > 0 {
			a.opts.Logger.Info("purged %d support message(s) older than %d days", n, a.Config.Support.MessageRetentionDays)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func waitReady(ctx context.Context, url string) bool {
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return false
}

// drainTimeout 是关闭时等待剩余请求结算的上限。
const drainTimeout = 10 * time.Second

// 生产模式的关闭时序（从收到信号算起）。上游 Start() 收到同一信号后调用不带期限的 Server.Shutdown()，
// 只要还有没结束的连接就不返回，所以由这里保证关闭有上限。
const (
	// shutdownPoll 是关闭期间断开“从未承载过请求”的连接的间隔；这类连接会让上游的关闭一直等下去。
	shutdownPoll = 100 * time.Millisecond
	// shutdownBackstop 是等上游 Start() 返回的上限：覆盖它等在途请求结束（Server.Shutdown）加上之后自己的清理。
	// 到期后不再等它，直接结算并关闭账本，让有序收尾先于进程管理器的强杀。
	// shutdownBackstop + forcedDrainLimit 必须小于强杀期限（scripts/dev/down.sh 为 30 秒，由测试核对）。
	shutdownBackstop = 20 * time.Second
	// forcedDrainLimit 是兜底路径里结算在途请求的上限；没结算完的留给下次启动的清扫。
	forcedDrainLimit = 5 * time.Second
)

// errShutdownForced 表示上游的关闭流程没有按期结束（或再次收到了信号）：账本已经关闭，上游自己的清理被跳过。
// 在途请求是否都结算完由 Run 在返回的错误里另外说明。
var errShutdownForced = errors.New("shutdown forced: the ledger was closed without waiting for the gateway to finish stopping")

// stopHooks 是 awaitStop 需要的外部动作，拆出来便于单独测试等待逻辑。
type stopHooks struct {
	// onSignal 在第一次收到信号时调用一次。
	onSignal func(os.Signal)
	// closeUnused 断开从未承载过请求的连接。
	closeUnused func()
	backstop    time.Duration
	poll        time.Duration
}

// awaitStop 等到网关结束并返回它的结果。forced 非空表示不再等它（兜底到期，或再次收到信号），内容是原因。
func awaitStop(sig <-chan os.Signal, served <-chan error, h stopHooks) (err error, forced string) {
	select {
	case err = <-served:
		return err, "" // 启动失败（例如端口被占用），或上游已经先处理完信号
	case s := <-sig:
		h.onSignal(s)
	}
	backstop := time.NewTimer(h.backstop)
	defer backstop.Stop()
	tick := time.NewTicker(h.poll)
	defer tick.Stop()
	for {
		select {
		case err = <-served:
			return err, ""
		case <-tick.C:
			h.closeUnused()
		case s := <-sig:
			return nil, fmt.Sprintf("received %v again", s)
		case <-backstop.C:
			return nil, fmt.Sprintf("the gateway is still running %s after the signal", h.backstop)
		}
	}
}

// Run 监听并阻塞到收到 SIGINT/SIGTERM。wrapper 自己也订阅信号：立即进入 draining，并保证关闭有上限
// （上游 Start 的信号处理与之并存）。再次收到信号时不再等上游，直接走兜底路径。
func (a *App) Run() error {
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	a.startBackground()
	served := make(chan error, 1)
	go func() { served <- a.Gateway.Run() }()
	err, forced := awaitStop(sig, served, stopHooks{
		onSignal: func(s os.Signal) {
			a.opts.Logger.Info("received %v: draining, new inference requests get 503", s)
			a.Plugin.SetDraining()
			if a.Byok != nil {
				a.Byok.SetDraining()
			}
			a.cancel() // 后台任务现在就停：监听即将关闭，它们的回环调用只会失败
		},
		closeUnused: func() {
			if n := a.Gateway.CloseUnusedConnections(); n > 0 {
				a.opts.Logger.Info("closed %d connection(s) that never sent a request so the HTTP server can stop", n)
			}
		},
		backstop: shutdownBackstop,
		poll:     shutdownPoll,
	})
	if forced != "" {
		// 原因可能是请求卡住、上游清理耗时，或上游没有收到信号；这里不做推断，只记录触发条件。
		a.opts.Logger.Error("shutdown forced (%s): settling in-flight requests and closing the ledger without waiting for the gateway to stop", forced)
		if !a.finishForced() {
			return fmt.Errorf("%w; in-flight requests were not all settled within %s and are left to the startup sweep", errShutdownForced, forcedDrainLimit)
		}
		return errShutdownForced
	}
	a.drain()
	a.close()
	return err
}

// finishForced 是兜底路径的收尾：上游还卡着，但账本必须先结算并关闭。返回在途请求是否在期限内结算完；
// 没结算完时照样关闭 store，剩下的由下次启动的清扫处理。
func (a *App) finishForced() (settled bool) {
	done := make(chan struct{})
	go func() {
		a.drain()
		close(done)
	}()
	select {
	case <-done:
		settled = true
	case <-time.After(forcedDrainLimit):
		a.opts.Logger.Warn("settling in-flight requests is still running after %s; closing the store anyway, the startup sweep settles what is left", forcedDrainLimit)
	}
	a.close()
	return settled
}

func (a *App) drain() {
	a.Plugin.SetDraining()
	if a.Byok != nil {
		a.Byok.SetDraining()
	}
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	if a.Byok != nil {
		a.Byok.Drain(ctx)
	}
	if n := a.Plugin.Drain(ctx); n > 0 {
		a.opts.Logger.Info("drain: finalized %d in-flight requests before closing the store", n)
	}
}

// Serve 在给定监听器上服务（测试用）；用 Shutdown 结束。
func (a *App) Serve(ln net.Listener) error {
	a.startBackground()
	return a.Gateway.Serve(ln)
}

// Shutdown 按 Run 的关闭顺序关闭（测试用）：draining → 停止 HTTP 服务 → 结算剩余请求 → 停止后台任务 → 关闭 store。
func (a *App) Shutdown(ctx context.Context) error {
	a.Plugin.SetDraining()
	if a.Byok != nil {
		a.Byok.SetDraining()
	}
	err := a.Gateway.Shutdown(ctx)
	a.drain()
	a.close()
	return err
}

func (a *App) close() {
	a.closeMu.Lock()
	defer a.closeMu.Unlock()
	if a.closed {
		return
	}
	a.closed = true
	if a.cancel != nil {
		a.cancel()
	}
	a.bgWG.Wait()
	if a.Plugin != nil {
		_ = a.Plugin.Cleanup()
	}
	if a.Store != nil {
		_ = a.Store.Close()
	}
}
