// Command jevgw 是嵌入固定版本 Bifrost 的企业 LLM 网关（KTD1）：同一进程提供 OpenAI 兼容推理接口、
// Bifrost 控制台与 admin API，以及 /jev 控制面。装配顺序见 internal/app 与 KTD23。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/app"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "jevgw: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	appDir := flag.String("app-dir", "", "Bifrost app directory (required; scripts use .devenv/run/bifrost)")
	dbPath := flag.String("db", ".devenv/run/jev.db", "jev.db path")
	host := flag.String("host", "127.0.0.1", "listen host")
	port := flag.Int("port", 8080, "listen port")
	modelsPath := flag.String("models", "config/models.yaml", "model registry")
	configPath := flag.String("config", "config/jev.yaml", "runtime configuration (copy config/jev.example.yaml)")
	logLevel := flag.String("log-level", "info", "log level: debug, info, warn, error")
	evalReport := flag.String("eval-report", "eval/out/report.json", "routing evaluation report shown on the developer overview (jevctl eval output)")
	flag.Parse()

	if *appDir == "" {
		return fmt.Errorf("-app-dir is required (an empty app-dir would make Bifrost write to ~/.config/bifrost)")
	}
	absAppDir, err := filepath.Abs(*appDir)
	if err != nil {
		return err
	}
	if _, err := os.Stat(*configPath); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s not found; copy config/jev.example.yaml or pass -config", *configPath)
	}
	devMode := os.Getenv("JEV_DEV_MODE") == "1"
	if devMode && !isLoopback(*host) {
		return fmt.Errorf("dev mode only listens on a loopback address, got %q", *host)
	}
	logger := bifrost.NewDefaultLogger(schemas.LogLevel(*logLevel))
	if devMode {
		logger.Warn("JEV_DEV_MODE=1: development capabilities are enabled; do not expose this process")
	}
	if !isLoopback(*host) {
		// 本期不做 TLS：对外监听时领取的 Key 与 principal token 都走明文 HTTP（威胁模型）。
		logger.Warn("listening on non-loopback address %q over plain HTTP: revealed keys and principal tokens cross the network unencrypted; put a TLS terminator in front before exposing this process", *host)
	}
	a, err := app.Build(context.Background(), app.Options{
		AppDir: absAppDir, DBPath: *dbPath, ListenHost: *host, ListenPort: *port,
		ModelsPath: *modelsPath, ConfigPath: *configPath, Version: version, Logger: logger, DevMode: devMode, EvalReportPath: *evalReport,
	})
	if err != nil {
		return err
	}
	if disabled := a.Registry.Disabled(); len(disabled) > 0 {
		logger.Info("models disabled because their environment variables are unset: %v", disabled)
	}
	return a.Run()
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
