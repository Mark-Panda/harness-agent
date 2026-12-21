package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/platform/ratelimit"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHTTPAndGRPCErrorMappingsPass2(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantHTTP int
		wantGRPC codes.Code
	}{
		{"idempotency_conflict", biz.ErrIdempotencyConflict, http.StatusConflict, codes.Aborted},
		{"user_skill_status_conflict", biz.ErrUserSkillStatusConflict, http.StatusConflict, codes.FailedPrecondition},
		{"synthesis_disabled", biz.ErrSkillSynthesisDisabled, http.StatusConflict, codes.FailedPrecondition},
		{"synthesis_in_progress", biz.ErrSkillSynthesisInProgress, http.StatusConflict, codes.Aborted},
		{"deadline_exceeded", context.DeadlineExceeded, http.StatusServiceUnavailable, codes.DeadlineExceeded},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		writePlatformError(rec, tc.err)
		if rec.Code != tc.wantHTTP {
			t.Fatalf("%s HTTP status = %d, want %d", tc.name, rec.Code, tc.wantHTTP)
		}
		if gotCode := status.Code(grpcError(tc.err)); gotCode != tc.wantGRPC {
			t.Fatalf("%s gRPC code = %v, want %v", tc.name, gotCode, tc.wantGRPC)
		}
	}
}

type failingRateLimiter struct {
	err     error
	allowed bool
	lastKey string
}

func (f *failingRateLimiter) Allow(_ context.Context, key string) (ratelimit.Result, error) {
	f.lastKey = key
	if f.err != nil {
		return ratelimit.Result{}, f.err
	}
	return ratelimit.Result{Allowed: f.allowed}, nil
}

func (f *failingRateLimiter) Reset(context.Context, string) error { return nil }

func TestGRPCRateLimitInterceptorsDistinguishOutageAndEnforceIP(t *testing.T) {
	noop := func(context.Context, any) (any, error) { return "ok", nil }
	outage := &failingRateLimiter{err: errors.New("redis down")}

	_, err := grpcGlobalRateLimitInterceptor(outage)(context.Background(), nil, &grpc.UnaryServerInfo{}, noop)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("global outage code = %v, want Unavailable", status.Code(err))
	}
	_, err = grpcIPRateLimitInterceptor(outage)(context.Background(), nil, &grpc.UnaryServerInfo{}, noop)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("ip outage code = %v, want Unavailable", status.Code(err))
	}

	denied := &failingRateLimiter{allowed: false}
	_, err = grpcIPRateLimitInterceptor(denied)(context.Background(), nil, &grpc.UnaryServerInfo{}, noop)
	if status.Code(err) != codes.ResourceExhausted || !strings.HasPrefix(denied.lastKey, "api_ip:") {
		t.Fatalf("ip denied = (%v, key=%q)", status.Code(err), denied.lastKey)
	}
}

func TestApprovalResponseRedactsSensitiveArgumentsAndResults(t *testing.T) {
	payload := approvalResponse(biz.ToolApproval{
		ID:         uuid.New(),
		Arguments:  json.RawMessage(`{"headers":{"Authorization":"Bearer super-secret-token","Cookie":"sid=secretcookie"},"cmd":"ls"}`),
		ResultJSON: json.RawMessage(`{"set_cookie":"session=topsecret","status":"ok"}`),
	})
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	if strings.Contains(text, "super-secret-token") || strings.Contains(text, "secretcookie") || strings.Contains(text, "topsecret") {
		t.Fatalf("approvalResponse leaked secret: %s", text)
	}
	if !strings.Contains(text, `"cmd":"ls"`) || !strings.Contains(text, `"status":"ok"`) {
		t.Fatalf("approvalResponse stripped safe fields: %s", text)
	}
}
