package bifrostboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bifrostserver "github.com/maximhq/bifrost/transports/v2/bifrost-http/server"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"

	"jevrouting/internal/bifrostui"
	"jevrouting/internal/models"
)

// DefaultJevMaxBodyBytes 是控制面 /jev 请求体上限；推理请求体由 Bifrost 的 max_request_body_size_mb 约束。
const DefaultJevMaxBodyBytes = 1 << 20

// Plugin 是要注册进 Bifrost 的插件及其执行位置。
type Plugin struct {
	Plugin    schemas.BasePlugin
	Placement schemas.PluginPlacement
	Order     int
}

// BootOptions 是 Boot 的输入。
type BootOptions struct {
	Registry *models.Registry
	Config   Options
	Version  string
	// Logger 必须非空；上游三个包的 logger 是包级变量，未设置会在 Bootstrap 中空指针崩溃。
	Logger  schemas.Logger
	Plugins []Plugin
	// JevHandler 处理 /jev/ 下除 /jev/healthz 与 /jev/readyz 之外的路径；为 nil 时只提供健康检查。
	JevHandler http.Handler
	// ByokHandler 处理不带 x-bf-vk 且 Bearer 不以 sk-bf- 开头的 /v1/chat/completions 与 /v1/models 请求。
	ByokHandler fasthttp.RequestHandler
	// Ready 是就绪检查（/jev/readyz）：返回是否就绪与各项检查的结果。为 nil 时 /jev/readyz 与 /jev/healthz 相同。
	Ready func(ctx context.Context) (bool, map[string]string)
	// AllowedHosts 是 Host 头允许的额外主机名（127.0.0.1、localhost、::1 总是允许）。
	AllowedHosts    []string
	JevMaxBodyBytes int
	// DevMode 为 false 时，安全自检失败即拒绝启动（KTD11）。
	DevMode bool
}

// Gateway 是已完成 Bootstrap 与挂载的嵌入式 Bifrost。
type Gateway struct {
	Server      *bifrostserver.BifrostHTTPServer
	ConfigBytes []byte
	SelfCheck   SelfCheckReport
	logger      schemas.Logger
	unused      *unusedConns
}

// CloseUnusedConnections 断开 HTTP 服务器上已经建立、但还没有承载过任何请求的连接，返回断开的数量。
// 只在关闭流程中使用：这类连接会让上游不带期限的 Server.Shutdown() 一直等下去（见 unusedConns）。
func (g *Gateway) CloseUnusedConnections() int {
	return g.unused.closeAll()
}

// SetLoggers 设置上游 lib、server、handlers 三个包的 logger。
func SetLoggers(l schemas.Logger) {
	lib.SetLogger(l)
	bifrostserver.SetLogger(l)
	handlers.SetLogger(l)
}

// RequireSecretsEnv 检查生成配置引用的环境变量都已设置：
// 缺少 admin 凭证时上游会静默跳过鉴权配置，缺少加密密钥时数据会以明文落盘。
func RequireSecretsEnv() error {
	var missing []string
	for _, k := range []string{EnvAdminUser, EnvAdminPassword, EnvEncryptionKey} {
		if os.Getenv(k) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required environment variables: %s (scripts/dev/up.sh writes them to .devenv/run/secrets.env)", strings.Join(missing, ", "))
	}
	return nil
}

// Boot 按 KTD1/KTD23 的启动顺序准备嵌入式 Bifrost：生成 datasheet 与 config.json → Bootstrap →
// 注册插件 → 挂载 /jev 与 Host 校验 → 安全自检。它不开始监听；之后调用 Run 或 Serve。
func Boot(ctx context.Context, opts BootOptions) (*Gateway, error) {
	if opts.Logger == nil {
		return nil, errors.New("bifrostboot: logger is required")
	}
	if opts.Registry == nil {
		return nil, errors.New("bifrostboot: model registry is required")
	}
	if err := RequireSecretsEnv(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.Config.AppDir, 0o700); err != nil {
		return nil, fmt.Errorf("create bifrost app-dir: %w", err)
	}
	files, err := WriteDatasheet(opts.Config.AppDir, opts.Registry)
	if err != nil {
		return nil, err
	}
	opts.Config.Datasheet = files
	cfgBytes, err := WriteConfig(opts.Registry, opts.Config)
	if err != nil {
		return nil, err
	}

	SetLoggers(opts.Logger)
	if !bifrostui.Built() {
		opts.Logger.Warn("Bifrost UI is not built (run scripts/dev/build-bifrost-ui.sh); the Bifrost console at / will return 404")
	}
	s := bifrostserver.NewBifrostHTTPServer(opts.Version, bifrostui.FS)
	s.AppDir = opts.Config.AppDir
	s.Host = opts.Config.ListenHost
	s.Port = strconv.Itoa(opts.Config.ListenPort)
	if err := s.Bootstrap(ctx); err != nil {
		return nil, fmt.Errorf("bootstrap bifrost: %w", err)
	}
	g := &Gateway{Server: s, ConfigBytes: cfgBytes, logger: opts.Logger, unused: newUnusedConns()}
	for _, p := range opts.Plugins {
		placement, order := p.Placement, p.Order
		if err := s.SyncLoadedPlugin(ctx, p.Plugin.GetName(), p.Plugin, &placement, &order); err != nil {
			_ = g.Shutdown(context.Background())
			return nil, fmt.Errorf("register plugin %s: %w", p.Plugin.GetName(), err)
		}
	}
	g.mount(opts)
	// 必须在 mount 之后：标记“已使用”的处理函数要包在最外层。/jev 路由与 Host 校验的拒绝都不经过上游的根处理函数，
	// 挂在里层会把先发过这类请求的连接误判为从未使用。
	g.unused.install(s.Server)

	g.SelfCheck = SelfCheck(ctx, s, opts.Registry)
	for _, p := range g.SelfCheck.Problems {
		opts.Logger.Error("security self-check: %s", p)
	}
	if !g.SelfCheck.OK() && !opts.DevMode {
		_ = g.Shutdown(context.Background())
		return nil, fmt.Errorf("security self-check failed: %s", strings.Join(g.SelfCheck.Problems, "; "))
	}
	return g, nil
}

// mount 包装上游根 handler：最外层校验 Host（挡 DNS 重绑定），/jev 前缀分流到控制面（KTD1、KTD11）。
// /jev 子 mux 再经上游 ServerRootHandler 包装，继承 panic 恢复、请求体上限与安全响应头。
func (g *Gateway) mount(opts BootOptions) {
	s := g.Server
	bifrostRoot := s.Server.Handler

	maxBody := opts.JevMaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultJevMaxBodyBytes
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /jev/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	// /jev/healthz 只说明进程活着；/jev/readyz 说明数据库可读、后台任务在运行，可以接流量（计划 003 的 KTD15）。
	mux.HandleFunc("GET /jev/readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		ready, checks := true, map[string]string{}
		if opts.Ready != nil {
			ready, checks = opts.Ready(r.Context())
		}
		status := "ready"
		if !ready {
			status = "not_ready"
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "checks": checks})
	})
	if opts.JevHandler != nil {
		mux.Handle("/jev/", opts.JevHandler)
	}
	adapted := fasthttpadaptor.NewFastHTTPHandler(mux)
	jevFast := func(ctx *fasthttp.RequestCtx) {
		if len(ctx.PostBody()) > maxBody {
			writeJSONError(ctx, fasthttp.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds the control-plane limit")
			return
		}
		adapted(ctx)
	}
	jevRoot := handlers.ServerRootHandler(s.CORSMiddleware, s.Config, jevFast)

	hosts := map[string]bool{"127.0.0.1": true, "localhost": true, "::1": true}
	for _, h := range opts.AllowedHosts {
		hosts[strings.ToLower(h)] = true
	}
	// 非回环的 -host 监听时，自身地址必须可作为 Host 头访问（机器人也经它回连）。
	if h := explicitListenHost(opts.Config.ListenHost); h != "" {
		hosts[strings.ToLower(h)] = true
	}
	s.Server.Handler = func(ctx *fasthttp.RequestCtx) {
		if !hosts[hostname(string(ctx.Host()))] {
			writeJSONError(ctx, fasthttp.StatusForbidden, "host_not_allowed", "host header is not allowed")
			return
		}
		path := string(ctx.Path())
		if path == "/jev" || strings.HasPrefix(path, "/jev/") {
			// Bifrost 的 CORS 总是放行任意 localhost 来源；/jev 额外要求严格同源（含预检请求）。
			if origin := string(ctx.Request.Header.Peek("Origin")); origin != "" && origin != "http://"+string(ctx.Host()) {
				writeJSONError(ctx, fasthttp.StatusForbidden, "cross_origin_forbidden", "cross-origin requests to /jev are not allowed")
				return
			}
			jevRoot(ctx)
			return
		}
		if opts.ByokHandler != nil && isByokPath(path) && shouldRouteToByok(ctx) {
			opts.ByokHandler(ctx)
			return
		}
		bifrostRoot(ctx)
	}
}

func isByokPath(path string) bool {
	return path == "/v1/chat/completions" || path == "/v1/models"
}

func shouldRouteToByok(ctx *fasthttp.RequestCtx) bool {
	if len(ctx.Request.Header.Peek("x-bf-vk")) > 0 {
		return false
	}
	auth := strings.TrimSpace(string(ctx.Request.Header.Peek("Authorization")))
	if scheme, tok, ok := strings.Cut(auth, " "); ok && strings.EqualFold(scheme, "Bearer") {
		if strings.HasPrefix(strings.TrimSpace(tok), "sk-bf-") {
			return false
		}
	}
	for _, h := range []string{"x-api-key", "x-goog-api-key", "api-key", "xi-api-key"} {
		if strings.HasPrefix(strings.TrimSpace(string(ctx.Request.Header.Peek(h))), "sk-bf-") {
			return false
		}
	}
	return true
}

func hostname(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(strings.Trim(h, "[]"))
	}
	return strings.ToLower(strings.Trim(hostport, "[]"))
}

func writeJSONError(ctx *fasthttp.RequestCtx, status int, code, msg string) {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": msg}})
	ctx.SetStatusCode(status)
	ctx.SetContentType("application/json")
	ctx.SetBody(body)
}

// Run 使用上游 Start()：自行监听 Host:Port，收到 SIGINT/SIGTERM 后执行完整的上游关闭流程。
func (g *Gateway) Run() error {
	return g.Server.Start()
}

// Serve 在给定 listener 上提供服务，直到 Shutdown（测试与随机端口场景；上游 Start() 无法在没有
// 进程信号的情况下停止，也拿不到实际监听端口）。
func (g *Gateway) Serve(ln net.Listener) error {
	return g.Server.Server.Serve(ln)
}

// Shutdown 按上游 Start() 的关闭顺序释放资源，只使用导出成员（未导出的后台任务随 Ctx 取消而停止）。
// 用于 Serve 模式与启动失败时的清理。
// ctx 限定 HTTP 服务器等待连接结束的时间：到期后仍会继续释放其余资源并返回该错误，
// 期限内没有结束的请求可能被中断。
func (g *Gateway) Shutdown(ctx context.Context) error {
	s := g.Server
	var errs []error
	if s.IntegrationHandler != nil {
		s.IntegrationHandler.Close()
	}
	if s.Server != nil {
		// 必须带上 ctx：fasthttp 把尚未发送首个请求的连接算作活跃连接，关闭时不会主动断开它；
		// 不带期限的 Shutdown() 会一直等到客户端自己关闭（例如连接池里预拨号但没用上的连接）。
		if err := s.Server.ShutdownWithContext(ctx); err != nil {
			g.logger.Warn("http server shutdown stopped waiting for open connections (%v); releasing the remaining resources anyway", err)
			errs = append(errs, fmt.Errorf("http server: %w", err))
		}
	}
	if s.Ctx != nil {
		s.Ctx.Cancel()
	}
	if s.WarpHandler != nil {
		s.WarpHandler.Shutdown()
	}
	s.CloseAgentGateway()
	if s.Client != nil {
		s.Client.Shutdown() // 会调用已注册 LLM 插件的 Cleanup
	}
	if s.LogsCleaner != nil {
		s.LogsCleaner.StopCleanupRoutine()
	}
	if s.AsyncJobCleaner != nil {
		s.AsyncJobCleaner.StopCleanupRoutine()
	}
	if s.WebhookDispatcher != nil {
		s.WebhookDispatcher.Stop()
	}
	if s.WSTicketStore != nil {
		s.WSTicketStore.Stop()
	}
	if s.TempTokenSweepWorker != nil {
		s.TempTokenSweepWorker.Stop()
	}
	if s.ClientGateways != nil {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		s.ClientGateways.Close(cctx)
		cancel()
	}
	if s.GovernanceHandler != nil {
		s.GovernanceHandler.StopExpiryCleanupScheduler()
	}
	s.SidekiqDispatcherStop()
	if s.SidekiqRunner != nil {
		s.SidekiqRunner.Shutdown()
	}
	if s.Config != nil {
		s.Config.Close(ctx) // 关闭 config.db、logs.db 等存储
	}
	return errors.Join(errs...)
}
