package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	harnessv1 "github.com/Mark-Panda/harness-agent/api/harness/v1"
	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/platform/config"
	"github.com/Mark-Panda/harness-agent/internal/platform/observability"
	"github.com/Mark-Panda/harness-agent/internal/service"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// GRPCServer 是 gRPC 传输层包装，实现 Kratos transport.Server 的 Start/Stop 契约。
type GRPCServer struct {
	addr     string
	server   *grpc.Server
	mu       sync.Mutex
	listener net.Listener
}

type grpcServerConfig struct {
	limits APILimiters
	tls    config.HTTPTLSConfig
}

// GRPCServerOption 配置 gRPC 服务的可选限流与 TLS 能力。
type GRPCServerOption func(*grpcServerConfig)

// WithGRPCRateLimits 为 gRPC 挂载与 HTTP 一致的全局与用户维度限流器。
func WithGRPCRateLimits(limits APILimiters) GRPCServerOption {
	return func(cfg *grpcServerConfig) {
		cfg.limits = limits
	}
}

// WithGRPCTLS 为 gRPC 启用 TLS 证书（与 HTTP TLS 策略对齐）。
func WithGRPCTLS(tlsCfg config.HTTPTLSConfig) GRPCServerOption {
	return func(cfg *grpcServerConfig) {
		cfg.tls = tlsCfg
	}
}

// NewGRPCServer 注册全部平台 gRPC 服务，并挂载追踪、限流与 Bearer 鉴权一元拦截器。
func NewGRPCServer(addr string, auth AuthApplication, platform *service.PlatformService, opts ...GRPCServerOption) (*GRPCServer, error) {
	if strings.TrimSpace(addr) == "" || auth == nil || platform == nil {
		return nil, errors.New("gRPC address, auth and platform services are required")
	}
	var cfg grpcServerConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	serverOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(
			grpcTracingUnaryInterceptor(),
			grpcGlobalRateLimitInterceptor(cfg.limits.Global),
			grpcIPRateLimitInterceptor(cfg.limits.IP),
			authUnaryInterceptor(auth),
			grpcUserRateLimitInterceptor(cfg.limits.User),
		),
	}
	if cfg.tls.Enabled {
		certificate, err := tls.LoadX509KeyPair(cfg.tls.CertFile, cfg.tls.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load gRPC TLS certificate: %w", err)
		}
		minVersion := uint16(tls.VersionTLS13)
		if cfg.tls.MinVersion == "1.2" {
			minVersion = tls.VersionTLS12
		}
		serverOpts = append(serverOpts, grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{certificate}, MinVersion: minVersion,
		})))
	}
	platformServer := &platformGRPCServer{platform: platform}
	server := grpc.NewServer(serverOpts...)
	harnessv1.RegisterProviderServiceServer(server, platformServer)
	harnessv1.RegisterModelCatalogServiceServer(server, platformServer)
	harnessv1.RegisterModelPolicyServiceServer(server, platformServer)
	harnessv1.RegisterAgentServiceServer(server, platformServer)
	harnessv1.RegisterUserSkillServiceServer(server, platformServer)
	harnessv1.RegisterConversationServiceServer(server, platformServer)
	return &GRPCServer{addr: addr, server: server}, nil
}

// Start 监听配置地址并阻塞提供 gRPC 服务。
func (s *GRPCServer) Start(context.Context) error {
	listener, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("listen gRPC %s: %w", s.addr, err)
	}
	s.mu.Lock()
	s.listener = listener
	s.mu.Unlock()
	if err := s.server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

// listenAddr 并发安全地返回当前监听地址，未启动时返回空串。
func (s *GRPCServer) listenAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Stop 在上下文截止时间内优雅停止 gRPC 服务，超时则强制关闭避免阻塞关停。
func (s *GRPCServer) Stop(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.server.GracefulStop()
		close(done)
	}()
	if ctx == nil {
		<-done
	} else {
		select {
		case <-done:
		case <-ctx.Done():
			s.server.Stop()
			<-done
		}
	}
	s.mu.Lock()
	listener := s.listener
	s.listener = nil
	s.mu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	return nil
}

type grpcMetadataCarrier metadata.MD

func (c grpcMetadataCarrier) Get(key string) string {
	vals := metadata.MD(c).Get(key)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func (c grpcMetadataCarrier) Set(key, value string) {
	metadata.MD(c).Set(key, value)
}

func (c grpcMetadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

func grpcTracingUnaryInterceptor() grpc.UnaryServerInterceptor {
	tracer := otel.Tracer("harness-agent/grpc")
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			ctx = otel.GetTextMapPropagator().Extract(ctx, grpcMetadataCarrier(md))
		}
		ctx, span := tracer.Start(ctx, info.FullMethod, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		if sc := span.SpanContext(); sc.IsValid() {
			ctx = observability.WithTraceID(ctx, sc.TraceID().String())
		}
		resp, err := handler(ctx, request)
		if err != nil {
			observability.RecordSpanError(span, err)
		}
		return resp, err
	}
}

func grpcGlobalRateLimitInterceptor(limiter AuthRateLimiter) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if limiter != nil {
			res, err := limiter.Allow(ctx, "api_global")
			if err != nil {
				return nil, status.Error(codes.Unavailable, "rate_limit_unavailable")
			}
			if !res.Allowed {
				return nil, status.Error(codes.ResourceExhausted, "rate_limited")
			}
		}
		return handler(ctx, request)
	}
}

func grpcIPRateLimitInterceptor(limiter AuthRateLimiter) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if limiter != nil {
			ip := "unknown"
			if p, ok := peer.FromContext(ctx); ok && p != nil && p.Addr != nil {
				host, _, err := net.SplitHostPort(p.Addr.String())
				if err == nil && strings.TrimSpace(host) != "" {
					ip = host
				} else if raw := strings.TrimSpace(p.Addr.String()); raw != "" {
					ip = raw
				}
			}
			res, err := limiter.Allow(ctx, "api_ip:"+ip)
			if err != nil {
				return nil, status.Error(codes.Unavailable, "rate_limit_unavailable")
			}
			if !res.Allowed {
				return nil, status.Error(codes.ResourceExhausted, "rate_limited")
			}
		}
		return handler(ctx, request)
	}
}

func grpcUserRateLimitInterceptor(limiter AuthRateLimiter) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if limiter != nil {
			if principal, ok := biz.PrincipalFromContext(ctx); ok {
				res, err := limiter.Allow(ctx, "api_user:"+principal.UserID.String())
				if err != nil {
					return nil, status.Error(codes.Unavailable, "rate_limit_unavailable")
				}
				if !res.Allowed {
					return nil, status.Error(codes.ResourceExhausted, "rate_limited")
				}
			}
		}
		return handler(ctx, request)
	}
}

// authUnaryInterceptor 从 metadata 读取 Bearer Token 并注入 Principal，缺失或无效时返回 Unauthenticated。
func authUnaryInterceptor(auth AuthApplication) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "unauthenticated")
		}
		values := md.Get("authorization")
		if len(values) == 0 {
			return nil, status.Error(codes.Unauthenticated, "unauthenticated")
		}
		parts := strings.SplitN(values[0], " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.TrimSpace(parts[1]) == "" {
			return nil, status.Error(codes.Unauthenticated, "unauthenticated")
		}
		principal, err := auth.Authenticate(ctx, strings.TrimSpace(parts[1]))
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, "unauthenticated")
		}
		observability.AnnotateSpanUser(ctx, principal.UserID.String())
		return handler(biz.WithPrincipal(ctx, principal), request)
	}
}

// grpcPrincipal 读取拦截器注入的调用者身份，缺失时按未认证处理。
func grpcPrincipal(ctx context.Context) (biz.Principal, error) {
	principal, ok := biz.PrincipalFromContext(ctx)
	if !ok {
		return biz.Principal{}, status.Error(codes.Unauthenticated, "unauthenticated")
	}
	return principal, nil
}

// grpcError 把领域错误映射为稳定 gRPC 状态码。
func grpcError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, biz.ErrForbidden):
		return status.Error(codes.PermissionDenied, "forbidden")
	case errors.Is(err, biz.ErrQuotaExceeded):
		return status.Error(codes.ResourceExhausted, "quota_exceeded")
	case errors.Is(err, biz.ErrBudgetExceeded):
		return status.Error(codes.ResourceExhausted, "budget_exceeded")
	case errors.Is(err, biz.ErrResourceNotFound):
		return status.Error(codes.NotFound, "resource_not_found")
	case errors.Is(err, biz.ErrResourceConflict):
		return status.Error(codes.Aborted, "resource_conflict")
	case errors.Is(err, biz.ErrIdempotencyConflict):
		return status.Error(codes.Aborted, "idempotency_conflict")
	case errors.Is(err, biz.ErrUserSkillStatusConflict):
		return status.Error(codes.FailedPrecondition, "user_skill_status_conflict")
	case errors.Is(err, biz.ErrSkillSynthesisDisabled):
		return status.Error(codes.FailedPrecondition, "synthesis_disabled")
	case errors.Is(err, biz.ErrSkillSynthesisInProgress):
		return status.Error(codes.Aborted, "synthesis_in_progress")
	case errors.Is(err, biz.ErrInvalidConfig):
		return status.Error(codes.InvalidArgument, "invalid_configuration")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "dependency_timeout")
	default:
		return status.Error(codes.Internal, "internal_error")
	}
}
