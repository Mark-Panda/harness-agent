package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/service"
	"github.com/Mark-Panda/harness-agent/internal/service/mocks"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"
)

type fakeStatefulDeletionRepo struct {
	fakeAccountDeletionRepository
	item  biz.DeletionRequest
	items []biz.DeletionRequest
	err   error
}

func (f *fakeStatefulDeletionRepo) Get(_ context.Context, _, _ uuid.UUID) (biz.DeletionRequest, error) {
	if f.err != nil {
		return biz.DeletionRequest{}, f.err
	}
	return f.item, nil
}

func (f *fakeStatefulDeletionRepo) List(_ context.Context, _ uuid.UUID, _ int, _ string) (biz.Page[biz.DeletionRequest], error) {
	if f.err != nil {
		return biz.Page[biz.DeletionRequest]{}, f.err
	}
	return biz.Page[biz.DeletionRequest]{Items: f.items}, nil
}

type fakeRouteHealthReader struct {
	state biz.RouteHealthState
	err   error
}

func (f *fakeRouteHealthReader) RouteHealthState(_ context.Context, _, _ string) (biz.RouteHealthState, error) {
	return f.state, f.err
}

// TestDeletionExportRoutingAndAdminAuthEndpoints 覆盖 deletion.go、routing.go 与 auth.go 管理员写接口。
func TestDeletionExportRoutingAndAdminAuthEndpoints(t *testing.T) {
	ctrl := gomock.NewController(t)
	providerRepo := mocks.NewMockProviderRepository(ctrl)
	cipher := mocks.NewMockCredentialCipher(ctrl)
	modelRepo := mocks.NewMockModelRepository(ctrl)
	policyRepo := mocks.NewMockPolicyRepository(ctrl)
	agentRepo := mocks.NewMockAgentRepository(ctrl)
	sessionRepo := mocks.NewMockSessionRepository(ctrl)

	providers, _ := biz.NewProviderService(providerRepo, cipher)
	models, _ := biz.NewModelService(modelRepo)
	policies, _ := biz.NewPolicyService(policyRepo)
	agents, _ := biz.NewAgentService(agentRepo, biz.QuotaLimits{})
	sessions, _ := biz.NewSessionService(sessionRepo, biz.QuotaLimits{})
	platform, _ := service.NewPlatformService(providers, models, policies, &biz.SkillService{}, &biz.MCPService{}, agents, sessions, &biz.RunService{}, &biz.IdempotencyService{})

	principal := biz.Principal{UserID: uuid.New(), Role: biz.RoleAdmin}
	sessionID := uuid.New()
	deletionID := uuid.New()
	now := time.Now().UTC()

	deletionRepo := &fakeStatefulDeletionRepo{
		item: biz.DeletionRequest{
			ID: deletionID, UserID: principal.UserID, ResourceType: biz.DeletionResourceSession,
			ResourceID: sessionID.String(), Status: biz.DeletionPending, RequestedSource: "web",
			MaxAttempts: 5, CreatedAt: now,
		},
	}
	deletionRepo.items = []biz.DeletionRequest{deletionRepo.item}
	deletionSvc, err := biz.NewDeletionService(deletionRepo, sessionRepo, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	exportSvc, err := biz.NewExportService(
		sessionRepo,
		&fakeAccountSummaryRepository{summaries: []biz.SessionSummary{{ID: uuid.New(), SessionID: sessionID, UserID: principal.UserID, Version: 1, SummaryText: "sum"}}},
		&fakeAccountFactRepository{facts: []biz.MemoryFact{{ID: uuid.New(), SessionID: &sessionID, Key: "lang", Value: json.RawMessage(`"zh"`)}}},
		&fakeAccountVectorRepository{vectors: []biz.MemoryVector{{ID: uuid.New(), SessionID: &sessionID, Content: "note"}}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	platform.WithDeletion(deletionSvc, exportSvc)

	modelID := uuid.New()
	routingSvc, err := biz.NewRoutingHealthService(modelRepo, &fakeRouteHealthReader{
		state: biz.RouteHealthState{Failures: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	platform.WithRoutingHealth(routingSvc)

	authStub := &fakeAuthApplication{principal: principal}
	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("Harness")}}, authStub, nil, platform)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer access")
		req.Header.Set("Origin", "http://example.com")
		req.Host = "example.com"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Deletion & Export endpoints
	sessionRepo.EXPECT().GetSession(gomock.Any(), principal.UserID, sessionID).Return(biz.Session{ID: sessionID, UserID: principal.UserID, Status: biz.SessionActive}, nil)
	if rec := do(http.MethodPost, "/api/v1/sessions/"+sessionID.String()+"/deletion?source=web", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("requestSessionDeletion = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/sessions/bad-id/deletion", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("requestSessionDeletion bad id = %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/memory/deletion?source=web", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("requestMemoryDeletion = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/deletions/"+deletionID.String(), ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), deletionID.String()) {
		t.Fatalf("getDeletion = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/deletions/bad-id", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("getDeletion bad id = %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/deletions?limit=10", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), deletionID.String()) {
		t.Fatalf("listDeletions = %d %s", rec.Code, rec.Body.String())
	}

	sessionRepo.EXPECT().GetSession(gomock.Any(), principal.UserID, sessionID).Return(biz.Session{ID: sessionID, UserID: principal.UserID, Title: "demo"}, nil)
	sessionRepo.EXPECT().ListMessages(gomock.Any(), principal.UserID, sessionID, gomock.Any(), gomock.Any()).Return(biz.Page[biz.Message]{}, nil)
	if rec := do(http.MethodGet, "/api/v1/sessions/"+sessionID.String()+"/export", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Disposition"), sessionID.String()) {
		t.Fatalf("exportSession = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/memory/export", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Disposition"), "memory-export.json") {
		t.Fatalf("exportMemory = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Routing health endpoint
	modelRepo.EXPECT().ListModels(gomock.Any(), nil).Return([]biz.Model{{ID: modelID, ProviderID: uuid.New(), RemoteModelName: "gpt-4o", Status: biz.ModelEnabled}}, nil)
	if rec := do(http.MethodGet, "/api/v1/model-routing/health", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gpt-4o") {
		t.Fatalf("listRoutingHealth = %d %s", rec.Code, rec.Body.String())
	}

	// 3. Admin user creation & role update endpoints (auth.go)
	targetUserID := uuid.New()
	if rec := do(http.MethodPost, "/api/v1/admin/users", `{"username":"bob","password":"CorrectHorseBatteryStaple123!"}`); rec.Code != http.StatusCreated {
		t.Fatalf("createUser = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/admin/users/"+targetUserID.String()+"/role", `{"role":"admin","reason":"promotion"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("setUserRole = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/admin/users/bad-id/role", `{"role":"admin"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("setUserRole bad id = %d", rec.Code)
	}
	// Cross-origin rejection on admin write endpoints.
	crossReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users", strings.NewReader(`{"username":"c","password":"p"}`))
	crossReq.Header.Set("Authorization", "Bearer access")
	crossReq.Header.Set("Origin", "https://evil.example")
	crossReq.Host = "example.com"
	crossRec := httptest.NewRecorder()
	handler.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("cross origin createUser = %d", crossRec.Code)
	}

	// decodeOptionalJSON helper coverage
	var target map[string]string
	emptyReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	if !decodeOptionalJSON(httptest.NewRecorder(), emptyReq, &target) {
		t.Fatal("decodeOptionalJSON should accept empty body")
	}
	validReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":"b"}`))
	if !decodeOptionalJSON(httptest.NewRecorder(), validReq, &target) || target["a"] != "b" {
		t.Fatalf("decodeOptionalJSON valid = %v", target)
	}
}
