package server

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/platform/ratelimit"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestSPAHandlerBlocksAssetsDirectoryListing 验证访问 /assets/ 目录不会返回目录列表。
func TestSPAHandlerBlocksAssetsDirectoryListing(t *testing.T) {
	assets := fstest.MapFS{
		"index.html":        {Data: []byte("<html>ok</html>")},
		"assets/app-123.js": {Data: []byte("console.log(1)")},
	}
	handler := spaHandler(assets)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/assets/", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /assets/ status = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}
}

// TestSameOriginRequestChecksScheme 验证 HTTPS 请求拒绝 http 协议的跨协议 Origin。
func TestSameOriginRequestChecksScheme(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "https://app.example.com/api/v1/auth/login", nil)
	req.Host = "app.example.com"
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "http://app.example.com")
	if sameOriginRequest(req) {
		t.Fatalf("expected http origin against TLS request to be rejected")
	}
	req.Header.Set("Origin", "https://app.example.com")
	if !sameOriginRequest(req) {
		t.Fatalf("expected matching https origin to be accepted")
	}
}

// TestGRPCErrorMapsBudgetExceeded 验证 ErrBudgetExceeded 映射为 gRPC ResourceExhausted。
func TestGRPCErrorMapsBudgetExceeded(t *testing.T) {
	err := grpcError(biz.ErrBudgetExceeded)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("code = %v, want ResourceExhausted", status.Code(err))
	}
}

type stubRateLimiter struct {
	allow bool
}

func (s stubRateLimiter) Allow(context.Context, string) (ratelimit.Result, error) {
	return ratelimit.Result{Allowed: s.allow}, nil
}

func (s stubRateLimiter) Reset(context.Context, string) error { return nil }

// TestGRPCRateLimitAndTracingInterceptors 验证 gRPC 限流与追踪拦截器按预期生效。
func TestGRPCRateLimitAndTracingInterceptors(t *testing.T) {
	info := &grpc.UnaryServerInfo{FullMethod: "/harness.v1.AgentService/ListAgents"}
	okHandler := func(ctx context.Context, _ any) (any, error) { return "ok", nil }

	// 全局限流拒绝。
	_, err := grpcGlobalRateLimitInterceptor(stubRateLimiter{allow: false})(context.Background(), nil, info, okHandler)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("global rate limit code = %v, want ResourceExhausted", status.Code(err))
	}

	// 用户限流拒绝。
	ctx := biz.WithPrincipal(context.Background(), biz.Principal{UserID: uuid.New()})
	_, err = grpcUserRateLimitInterceptor(stubRateLimiter{allow: false})(ctx, nil, info, okHandler)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("user rate limit code = %v, want ResourceExhausted", status.Code(err))
	}

	// 追踪拦截器放行。
	resp, err := grpcTracingUnaryInterceptor()(context.Background(), nil, info, okHandler)
	if err != nil || resp != "ok" {
		t.Fatalf("tracing interceptor = %v, %v", resp, err)
	}

	// Stop 在短超时内返回。
	srv := &GRPCServer{server: grpc.NewServer()}
	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
}
