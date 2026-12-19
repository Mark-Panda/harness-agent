// Command sandbox-runner 运行仓库内置的独立 Sandbox Runner 与高风险 MCP 代理服务。
// 同时支持：
// 1. 作为 OpenSandbox 模式下的高风险 MCP 代理（/execute/mcp）；
// 2. 作为 provider=http 模式下的完整 HTTP Sandbox Runner（/execute、/execute/mcp、/release）。
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/data"
	"github.com/Mark-Panda/harness-agent/internal/platform/config"
	platformcrypto "github.com/Mark-Panda/harness-agent/internal/platform/crypto"
	"github.com/Mark-Panda/harness-agent/internal/platform/observability"
	"github.com/Mark-Panda/harness-agent/internal/sandboxrunner"
	"github.com/Mark-Panda/harness-agent/pkg/logging"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/redis/go-redis/v9"
)

func main() {
	if err := run(); err != nil {
		slog.Error("sandbox-runner stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadEnvironment(os.Getenv("APP_ENV"))
	if err != nil {
		return err
	}
	logger, err := logging.Setup(logging.Options{
		Level: cfg.Logging.Level, Format: cfg.Logging.Format,
		Service: "harness-sandbox-runner", Environment: cfg.Environment,
	})
	if err != nil {
		return fmt.Errorf("configure logging: %w", err)
	}
	slog.SetDefault(logger)
	tracingEndpoint := strings.TrimSpace(cfg.Observability.Tracing.OTLPEndpoint)
	if tracingEndpoint == "" {
		tracingEndpoint = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	}
	tracingService := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	if tracingService == "" {
		tracingService = "harness-sandbox-runner"
	}
	tracingInsecure := cfg.Observability.Tracing.Insecure
	if !tracingInsecure && cfg.Environment != "production" && strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_INSECURE")), "true") {
		tracingInsecure = true
	}
	shutdownTracing, err := observability.InitTracing(context.Background(), observability.TracingOptions{
		ServiceName:  tracingService,
		Environment:  cfg.Environment,
		OTLPEndpoint: tracingEndpoint,
		Insecure:     tracingInsecure,
		SampleRatio:  cfg.Observability.Tracing.SampleRatio,
	})
	if err != nil {
		return fmt.Errorf("configure tracing: %w", err)
	}
	defer func() {
		traceCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(traceCtx); err != nil {
			logger.Warn("shutdown tracing failed", "error", err)
		}
	}()

	runnerCfg := cfg.Agent.Sandbox.Runner
	if strings.TrimSpace(runnerCfg.Token) == "" {
		return fmt.Errorf("agent.sandbox.runner.token (SANDBOX_RUNNER_TOKEN) is required")
	}
	addr := strings.TrimSpace(runnerCfg.Address)
	if addr == "" {
		addr = "0.0.0.0:8081"
	}
	if cfg.Environment == "production" && runnerCfg.AllowInsecureBackend {
		return fmt.Errorf("agent.sandbox.runner.allow_insecure_backend must be false in production")
	}

	var mcpExec sandboxrunner.MCPToolExecutor
	if strings.TrimSpace(cfg.Data.Postgres.DSN) != "" {
		previousKeys := make([]platformcrypto.Key, 0, len(cfg.Credentials.PreviousKeys))
		for _, key := range cfg.Credentials.PreviousKeys {
			previousKeys = append(previousKeys, platformcrypto.Key{ID: key.ID, Secret: []byte(key.Secret)})
		}
		keyring, err := platformcrypto.NewKeyring(
			platformcrypto.Key{ID: cfg.Credentials.ActiveKeyID, Secret: []byte(cfg.Credentials.ActiveKeySecret)},
			previousKeys,
		)
		if err != nil {
			return fmt.Errorf("init credential keyring: %w", err)
		}
		appDB, err := data.OpenPostgres(cfg.Data.Postgres.DSN, cfg.Data.Postgres.MaxOpenConns)
		if err != nil {
			return fmt.Errorf("open postgres: %w", err)
		}
		defer func() {
			if sqlDB, closeErr := appDB.DB(); closeErr == nil {
				_ = sqlDB.Close()
			}
		}()
		mcpExec, err = sandboxrunner.NewMCPExecutor(data.NewCatalogRepository(appDB), keyring, sandboxrunner.MCPExecutorConfig{
			DefaultTimeout:      cfg.Agent.Worker.MCPTimeout.Duration,
			MaxResponseBytes:    cfg.Agent.Sandbox.MaxResponseBytes,
			AllowPrivateNetwork: runnerCfg.MCPAllowPrivateNetwork,
		})
		if err != nil {
			return fmt.Errorf("init mcp proxy executor: %w", err)
		}
	}

	var redisClient *redis.Client
	if strings.TrimSpace(cfg.Data.Redis.Address) != "" {
		redisClient = redis.NewClient(&redis.Options{Addr: cfg.Data.Redis.Address, Password: cfg.Data.Redis.Password})
		defer func() { _ = redisClient.Close() }()
		pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := redisClient.Ping(pingCtx).Err(); err != nil {
			slog.Warn("sandbox-runner redis unavailable; continuing without shared sandbox cache", "error", err)
			_ = redisClient.Close()
			redisClient = nil
		}
		cancel()
	}

	var backendRunner sandbox.LifecycleRunner
	if endpoint := strings.TrimSpace(runnerCfg.OpenSandboxEndpoint); endpoint != "" {
		osb := cfg.Agent.Sandbox.OpenSandbox
		if cfg.Environment == "production" && strings.ToLower(strings.TrimSpace(osb.DefaultNetworkAction)) != "deny" {
			return fmt.Errorf("agent.sandbox.opensandbox.default_network_action must be deny in production")
		}
		var sharedRedis redis.UniversalClient
		if redisClient != nil {
			sharedRedis = redisClient
		}
		osbRunner, err := sandbox.NewOpenSandboxRunner(sandbox.OpenSandboxConfig{
			Endpoint:             endpoint,
			APIKey:               runnerCfg.OpenSandboxAPIKey,
			AllowInsecure:        runnerCfg.AllowInsecureBackend,
			Image:                osb.Image,
			WorkspaceDir:         osb.WorkspaceDir,
			TTL:                  osb.TTL.Duration,
			ReadyTimeout:         osb.ReadyTimeout.Duration,
			Timeout:              cfg.Agent.Sandbox.Timeout.Duration,
			MaxResponseBytes:     cfg.Agent.Sandbox.MaxResponseBytes,
			MaxOutputBytes:       cfg.Agent.Tools.Shell.MaxOutputBytes,
			MaxReadBytes:         cfg.Agent.Tools.Files.MaxReadBytes,
			MaxWriteBytes:        cfg.Agent.Tools.Files.MaxWriteBytes,
			MaxResults:           cfg.Agent.Tools.Files.MaxResults,
			CPULimit:             osb.CPULimit,
			MemoryLimit:          osb.MemoryLimit,
			UseServerProxy:       osb.UseServerProxy,
			EndpointHostRewrite:  osb.EndpointHostRewrite,
			DefaultNetworkAction: osb.DefaultNetworkAction,
			EgressAllow:          []string(osb.EgressAllow),
			EgressDeny:           []string(osb.EgressDeny),
			Redis:                sharedRedis,
		})
		if err != nil {
			return fmt.Errorf("init opensandbox backend: %w", err)
		}
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = osbRunner.Close(closeCtx)
		}()
		backendRunner = osbRunner
	}

	handler, err := sandboxrunner.NewServer(sandboxrunner.Config{
		Token:            runnerCfg.Token,
		Runner:           backendRunner,
		MCP:              mcpExec,
		MaxRequestBytes:  runnerCfg.MaxRequestBytes,
		MaxResponseBytes: cfg.Agent.Sandbox.MaxResponseBytes,
		Logger:           slog.Default(),
	})
	if err != nil {
		return err
	}

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if runnerCfg.TLS.Enabled {
		minVersion := uint16(tls.VersionTLS13)
		if runnerCfg.TLS.MinVersion == "1.2" {
			minVersion = tls.VersionTLS12
		}
		httpServer.TLSConfig = &tls.Config{MinVersion: minVersion}
	}

	signalCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("sandbox-runner listening", "addr", addr, "tls", runnerCfg.TLS.Enabled,
			"opensandbox_backend", backendRunner != nil, "mcp_proxy", mcpExec != nil)
		if runnerCfg.TLS.Enabled {
			errCh <- httpServer.ListenAndServeTLS(runnerCfg.TLS.CertFile, runnerCfg.TLS.KeyFile)
		} else {
			errCh <- httpServer.ListenAndServe()
		}
	}()

	select {
	case <-signalCtx.Done():
		shutdownTimeout := cfg.Server.ShutdownTimeout.Duration
		if shutdownTimeout <= 0 {
			shutdownTimeout = 10 * time.Second
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	case serveErr := <-errCh:
		if errors.Is(serveErr, http.ErrServerClosed) {
			return nil
		}
		return serveErr
	}
}
