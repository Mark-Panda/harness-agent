package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	harnessv1 "github.com/Mark-Panda/harness-agent/api/harness/v1"
	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/service"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestClientIPResolverReadsAllXForwardedForHeaderLines(t *testing.T) {
	resolver, err := newClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	req.RemoteAddr = "10.0.0.5:43210"
	// Attacker supplies first header; HAProxy appends a second X-Forwarded-For header line with real IP.
	req.Header.Add("X-Forwarded-For", "203.0.113.99")
	req.Header.Add("X-Forwarded-For", "198.51.100.7")

	if got := resolver.resolve(req); got != "198.51.100.7" {
		t.Fatalf("resolve() = %q, want real client IP 198.51.100.7", got)
	}
}

func TestGRPCListDefaultsZeroLimitAndRejectsNilUserSkills(t *testing.T) {
	fixture := newPlatformCRUDFixture(t, biz.RoleUser)
	grpcServer := &platformGRPCServer{platform: fixture.platform}
	ctx := biz.WithPrincipal(context.Background(), fixture.principal)

	// 1. Proto3 default limit=0 must default to 20 instead of failing InvalidArgument.
	fixture.agents.EXPECT().ListAgents(gomock.Any(), fixture.principal.UserID, false, 20, "").
		Return(biz.Page[biz.Agent]{}, nil)
	if _, err := grpcServer.ListAgents(ctx, &harnessv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("ListAgents(default limit=0) error = %v", err)
	}

	fixture.sessions.EXPECT().ListSessions(gomock.Any(), fixture.principal.UserID, 20, "").
		Return(biz.Page[biz.Session]{}, nil)
	if _, err := grpcServer.ListSessions(ctx, &harnessv1.ListSessionsRequest{}); err != nil {
		t.Fatalf("ListSessions(default limit=0) error = %v", err)
	}

	sessionID := uuid.New()
	fixture.sessions.EXPECT().GetSession(gomock.Any(), fixture.principal.UserID, sessionID).
		Return(biz.Session{ID: sessionID, UserID: fixture.principal.UserID, Status: biz.SessionActive}, nil)
	fixture.sessions.EXPECT().ListMessages(gomock.Any(), fixture.principal.UserID, sessionID, 20, "").
		Return(biz.Page[biz.Message]{}, nil)
	if _, err := grpcServer.ListMessages(ctx, &harnessv1.ListMessagesRequest{SessionId: sessionID.String()}); err != nil {
		t.Fatalf("ListMessages(default limit=0) error = %v", err)
	}

	// 2. Nil platform.UserSkills must return codes.Unimplemented instead of panicking.
	nilSkillServer := &platformGRPCServer{platform: &service.PlatformService{}}
	if _, err := nilSkillServer.ListUserSkills(ctx, &harnessv1.ListUserSkillsRequest{}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("ListUserSkills with nil service error = %v, want Unimplemented", err)
	}
}
