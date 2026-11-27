// Package app 按 KTD23 的顺序装配 jevgw（L1）：配置与模型注册表 → jev.db（迁移、目录同步）→ principal token →
// Jev 分类器与路由器 → 账本 → 网关插件 → 机器人 → 控制面 → 嵌入式 Bifrost。cmd/jevgw 与端到端测试共用这份装配。
//
// 启动时在监听之前执行只涉及数据库的启动清扫（KTD23）；监听器就绪后启动机器人（outbox、到期与漂移清扫）与周期对账。
// 关闭顺序（U19）：收到信号即 draining（新推理请求 503）→ 上游停止 HTTP 服务并关闭 Bifrost client →
// 在上限时间内按已收集的证据结算剩余请求 → 停止后台任务 → 最后关闭 store。未能结算的留给下次启动的清扫器。
package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/config"
	"jevrouting/internal/controlplane"
	"jevrouting/internal/gateway"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/robot"
	"jevrouting/internal/router"
	"jevrouting/internal/store"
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
}

// App 是装配好的 jevgw。
type App struct {
	Gateway    *bifrostboot.Gateway
	Store      *store.Store
	Ledger     *ledger.Ledger
	Robot      *robot.Robot
	Reconciler *reconcile.Reconciler
	Plugin     *gateway.Plugin
	Control    *controlplane.Server
	Config     *config.Config
	Registry   *models.Registry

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
			a.close()
		}
	}()
	if err := syncDirectory(ctx, st, cfg); err != nil {
		return nil, err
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
	a.Ledger = ledger.New(st, nil)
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
	a.Robot = robot.New(st, admin, nil, robot.Config{}, o.Logger)
	rc := cfg.Reconcile
	grace := rc.GracePeriod.D()
	a.Reconciler = reconcile.New(st, a.Ledger, admin, nil, reconcile.Config{Grace: grace,
		SweepThreshold: max(rc.ProviderRequestTimeout.D(), rc.StreamIdleTimeout.D(), rc.MaxStreamDuration.D()) + grace},
		a.Plugin.Manager().Active, o.Logger)
	a.Control = controlplane.New(controlplane.Deps{Store: st, Ledger: a.Ledger, Registry: reg, Robot: a.Robot, Reconciler: a.Reconciler,
		Policy: cfg.Policy, Tokens: tokens, DevMode: o.DevMode, Logger: o.Logger})
	a.Gateway, err = bifrostboot.Boot(ctx, bifrostboot.BootOptions{
		Registry: reg,
		Config: bifrostboot.Options{AppDir: o.AppDir, ListenHost: o.ListenHost, ListenPort: o.ListenPort,
			BaseURLOverrides: o.BaseURLOverrides, ProviderRequestTimeout: cfg.Reconcile.ProviderRequestTimeout.D(),
			StreamIdleTimeout: cfg.Reconcile.StreamIdleTimeout.D()},
		Version: o.Version, Logger: o.Logger, DevMode: o.DevMode, JevHandler: a.Control,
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

func syncDirectory(ctx context.Context, st *store.Store, cfg *config.Config) error {
	depts := make([]store.Department, 0, len(cfg.Departments))
	for _, d := range cfg.Departments {
		depts = append(depts, store.Department{ID: d.ID, Name: d.Name})
	}
	principals := make([]store.Principal, 0, len(cfg.Principals))
	for _, p := range cfg.Principals {
		principals = append(principals, store.Principal{ID: p.ID, Name: p.Name, Role: string(p.Role), DepartmentID: p.Department})
	}
	_, err := st.SyncDirectory(ctx, depts, principals)
	return err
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
		a.Robot.Run(ctx, a.opts.RobotInterval)
	}()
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

// Run 监听并阻塞到收到 SIGINT/SIGTERM。wrapper 自己也订阅信号以立即进入 draining，与上游 Start 的信号处理并存。
func (a *App) Run() error {
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		if s, ok := <-sig; ok {
			a.opts.Logger.Info("received %v: draining, new inference requests get 503", s)
			a.Plugin.SetDraining()
		}
	}()
	a.startBackground()
	err := a.Gateway.Run()
	a.drain()
	a.close()
	return err
}

func (a *App) drain() {
	a.Plugin.SetDraining()
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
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
