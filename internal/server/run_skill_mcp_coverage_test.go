package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	harnessv1 "github.com/Mark-Panda/harness-agent/api/harness/v1"
	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/platform/auth"
	"github.com/Mark-Panda/harness-agent/internal/platform/config"
	"github.com/Mark-Panda/harness-agent/internal/service"
	"github.com/Mark-Panda/harness-agent/internal/service/mocks"
	"github.com/Mark-Panda/harness-agent/pkg/feishu"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakePlatformSkillBundleStore struct {
	skill biz.SkillTemplate
	files []biz.SkillBundleFile
	file  biz.SkillBundleFile
}

func (f *fakePlatformSkillBundleStore) ReplaceSkillBundle(_ context.Context, _, _ uuid.UUID, bundle biz.SkillBundleInfo, files []biz.SkillBundleFile, _ biz.OutboxEvent) error {
	f.skill.Bundle = bundle
	f.files = files
	return nil
}
func (f *fakePlatformSkillBundleStore) ListSkillFileMeta(_ context.Context, _ uuid.UUID) ([]biz.SkillBundleFile, error) {
	return f.files, nil
}
func (f *fakePlatformSkillBundleStore) GetSkillFile(_ context.Context, _ uuid.UUID, _ string) (biz.SkillBundleFile, error) {
	return f.file, nil
}
func (f *fakePlatformSkillBundleStore) SetSkillBundleExecution(_ context.Context, _, _ uuid.UUID, enabled bool, _ biz.OutboxEvent) error {
	f.skill.Bundle.ExecutionEnabled = enabled
	return nil
}

type fakeMCPCredAndProber struct {
	mcp   biz.MCP
	cred  biz.ProviderCredential
	tools []biz.MCPTool
}

func (f *fakeMCPCredAndProber) GetMCPCredential(_ context.Context, _ uuid.UUID) (biz.MCP, biz.ProviderCredential, error) {
	return f.mcp, f.cred, nil
}
func (f *fakeMCPCredAndProber) Open(_ string, _ []byte) ([]byte, error) {
	return []byte("secret-token"), nil
}
func (f *fakeMCPCredAndProber) ListTools(_ context.Context, _, _, _ string) ([]biz.MCPTool, error) {
	return f.tools, nil
}

type fakeModelCallStore struct {
	calls []biz.ModelCall
}

func (f *fakeModelCallStore) CreateModelCall(_ context.Context, call biz.ModelCall) (biz.ModelCall, error) {
	return call, nil
}
func (f *fakeModelCallStore) FinishModelCall(_ context.Context, _, _ uuid.UUID, _ biz.ModelCallUpdate) (biz.ModelCall, error) {
	return biz.ModelCall{}, nil
}
func (f *fakeModelCallStore) ListModelCalls(_ context.Context, _, _ uuid.UUID, _ int) ([]biz.ModelCall, error) {
	return f.calls, nil
}

// TestRunSkillMCPAndErrorMappingCoverage 覆盖 Run、Skill、MCP、BuiltinTools HTTP 接口与全部错误码映射分支。
func TestRunSkillMCPAndErrorMappingCoverage(t *testing.T) {
	ctrl := gomock.NewController(t)
	providerRepo := mocks.NewMockProviderRepository(ctrl)
	cipher := mocks.NewMockCredentialCipher(ctrl)
	modelRepo := mocks.NewMockModelRepository(ctrl)
	policyRepo := mocks.NewMockPolicyRepository(ctrl)
	skillRepo := mocks.NewMockSkillRepository(ctrl)
	mcpRepo := mocks.NewMockMCPRepository(ctrl)
	agentRepo := mocks.NewMockAgentRepository(ctrl)
	sessionRepo := mocks.NewMockSessionRepository(ctrl)
	runRepo := mocks.NewMockRunRepository(ctrl)

	providers, _ := biz.NewProviderService(providerRepo, cipher)
	models, _ := biz.NewModelService(modelRepo)
	policies, _ := biz.NewPolicyService(policyRepo)
	skillBundles := &fakePlatformSkillBundleStore{
		files: []biz.SkillBundleFile{{Path: "SKILL.md", MIME: "text/markdown", SizeBytes: 10, SHA256: "h1", Content: []byte("# doc")}},
		file:  biz.SkillBundleFile{Path: "SKILL.md", MIME: "text/markdown", SizeBytes: 10, SHA256: "h1", Content: []byte("# doc")},
	}
	skills, _ := biz.NewSkillService(skillRepo)
	skills.WithBundles(skillBundles)

	mcpID := uuid.New()
	mcpProber := &fakeMCPCredAndProber{
		mcp:   biz.MCP{ID: mcpID, Name: "docs", Endpoint: "https://mcp.example.com", AuthType: "bearer", KeyVersion: "v1", RiskLevel: "low", Status: "enabled"},
		cred:  biz.ProviderCredential{KeyVersion: "v1", Encrypted: []byte("enc")},
		tools: []biz.MCPTool{{Name: "search", Description: "search docs", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}
	mcps, _ := biz.NewMCPService(mcpRepo, cipher)
	mcps.WithProber(mcpProber, mcpProber, mcpProber)

	agents, _ := biz.NewAgentService(agentRepo, biz.QuotaLimits{})
	sessions, _ := biz.NewSessionService(sessionRepo, biz.QuotaLimits{})

	principal := biz.Principal{UserID: uuid.New(), Role: biz.RoleAdmin}
	sessionID := uuid.New()
	runID := uuid.New()
	now := time.Now().UTC()
	provID, modID := uuid.New(), uuid.New()
	dur := int64(120)
	runs, _ := biz.NewRunService(runRepo, sessionRepo, biz.WithModelCalls(&fakeModelCallStore{calls: []biz.ModelCall{{
		ID: uuid.New(), RunID: runID, AttemptNo: 1, ProviderID: &provID, ModelID: &modID,
		Status: "succeeded", InputTokens: 10, OutputTokens: 20, DurationMS: &dur, CreatedAt: now,
	}}}))

	userSkillStore := &fakeFullUserSkillStore{
		runs: []biz.SkillSynthesisRun{{ID: uuid.New(), UserID: principal.UserID, Date: "2026-12-19", Status: biz.SkillSynthesisRunStatus("completed")}},
	}
	userSkills, _ := biz.NewUserSkillService(userSkillStore)
	userSkills.WithSynthesisRuns(userSkillStore)

	platform, _ := service.NewPlatformService(providers, models, policies, skills, mcps, agents, sessions, runs, &biz.IdempotencyService{})
	platform.UserSkills = userSkills

	authStub := &fakeAuthApplication{principal: principal}
	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("Harness")}}, authStub, nil, platform)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer access")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Run endpoints: getRun, listRuns, listAdminRuns, runAttempts, reconcileRun, breakGlass, replayRun
	runRepo.EXPECT().GetRun(gomock.Any(), principal.UserID, runID).Return(biz.Run{ID: runID, UserID: principal.UserID, SessionID: sessionID, Mode: biz.AgentModeReact, Status: biz.RunCompleted}, nil)
	if rec := do(http.MethodGet, "/api/v1/runs/"+runID.String(), ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), runID.String()) {
		t.Fatalf("getRun = %d %s", rec.Code, rec.Body.String())
	}
	sessionRepo.EXPECT().GetSession(gomock.Any(), principal.UserID, sessionID).Return(biz.Session{ID: sessionID, UserID: principal.UserID}, nil)
	runRepo.EXPECT().ListRuns(gomock.Any(), principal.UserID, sessionID, 20, "").Return(biz.Page[biz.Run]{
		Items: []biz.Run{{ID: runID, UserID: principal.UserID, SessionID: sessionID, Status: biz.RunCompleted}},
	}, nil)
	if rec := do(http.MethodGet, "/api/v1/sessions/"+sessionID.String()+"/runs", ""); rec.Code != http.StatusOK {
		t.Fatalf("listRuns = %d %s", rec.Code, rec.Body.String())
	}
	runRepo.EXPECT().ListAllRuns(gomock.Any(), gomock.Any(), 20, "").Return(biz.Page[biz.RunSummary]{
		Items: []biz.RunSummary{{
			Run: biz.Run{ID: runID, UserID: principal.UserID, SessionID: sessionID, Mode: biz.AgentModeReact, Status: biz.RunCompleted},
			Source: biz.SessionSourceWeb, SessionTitle: "chat", Username: "admin",
		}},
	}, nil)
	if rec := do(http.MethodGet, "/api/v1/admin/runs?source=web&user_id="+principal.UserID.String(), ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "admin") {
		t.Fatalf("listAdminRuns = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/admin/runs?user_id=bad", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("listAdminRuns bad user_id = %d", rec.Code)
	}
	runRepo.EXPECT().GetRun(gomock.Any(), principal.UserID, runID).Return(biz.Run{ID: runID, UserID: principal.UserID, Status: biz.RunCompleted}, nil)
	if rec := do(http.MethodGet, "/api/v1/runs/"+runID.String()+"/attempts", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"attempt_no":1`) {
		t.Fatalf("runAttempts = %d %s", rec.Code, rec.Body.String())
	}
	runRepo.EXPECT().GetRun(gomock.Any(), principal.UserID, runID).Return(biz.Run{ID: runID, UserID: principal.UserID, Status: biz.RunReconciliationRequired}, nil)
	runRepo.EXPECT().FinishRunWithEvent(gomock.Any(), principal.UserID, runID, biz.RunReconciliationRequired, biz.RunCompleted, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(biz.Run{ID: runID, UserID: principal.UserID, Status: biz.RunCompleted}, nil)
	if rec := do(http.MethodPost, "/api/v1/runs/"+runID.String()+"/reconciliation", `{"outcome":"completed","reason":"verified externally"}`); rec.Code != http.StatusOK {
		t.Fatalf("reconcileRun = %d %s", rec.Code, rec.Body.String())
	}
	runRepo.EXPECT().GetRun(gomock.Any(), principal.UserID, runID).Return(biz.Run{ID: runID, UserID: principal.UserID, Status: biz.RunCompleted}, nil)
	runRepo.EXPECT().AppendEvent(gomock.Any(), gomock.Any()).Return(biz.RunEvent{Seq: 1}, nil)
	if rec := do(http.MethodPost, "/api/v1/admin/break-glass", `{"user_id":"`+principal.UserID.String()+`","run_id":"`+runID.String()+`","reason":"incident investigation"}`); rec.Code != http.StatusOK {
		t.Fatalf("breakGlass = %d %s", rec.Code, rec.Body.String())
	}
	// replayRun (job queue not configured returns 409 resource_conflict, covers handler path)
	runRepo.EXPECT().GetRun(gomock.Any(), principal.UserID, runID).Return(biz.Run{ID: runID, UserID: principal.UserID, Status: biz.RunFailed}, nil)
	if rec := do(http.MethodPost, "/api/v1/runs/"+runID.String()+"/replay", ""); rec.Code != http.StatusConflict {
		t.Fatalf("replayRun without queue = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Skill CRUD + bundle endpoints
	skillID := uuid.New()
	skillSample := biz.SkillTemplate{ID: skillID, Name: "code-review", Description: "review", PromptTemplate: "check code", Version: 1, Status: biz.SkillDraft, Bundle: biz.SkillBundleInfo{Format: "skill-bundle/v1", Entrypoint: "SKILL.md", FileCount: 1, TotalBytes: 10, HasScripts: true, Digest: "h1"}}
	skillRepo.EXPECT().CreateSkill(gomock.Any(), principal.UserID, gomock.Any(), gomock.Any()).Return(skillSample, nil)
	if rec := do(http.MethodPost, "/api/v1/skills", `{"name":"code-review","description":"review","prompt_template":"check code","status":"draft"}`); rec.Code != http.StatusCreated {
		t.Fatalf("createSkill = %d %s", rec.Code, rec.Body.String())
	}
	skillRepo.EXPECT().GetSkill(gomock.Any(), skillID).Return(skillSample, nil).AnyTimes()
	skillRepo.EXPECT().UpdateSkill(gomock.Any(), principal.UserID, gomock.Any(), gomock.Any()).Return(skillSample, nil)
	if rec := do(http.MethodPut, "/api/v1/skills/"+skillID.String(), `{"name":"code-review","description":"review2","prompt_template":"check code","status":"draft"}`); rec.Code != http.StatusOK {
		t.Fatalf("updateSkill = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/skills/"+skillID.String(), ""); rec.Code != http.StatusOK {
		t.Fatalf("getSkill = %d %s", rec.Code, rec.Body.String())
	}
	skillRepo.EXPECT().ListSkills(gomock.Any()).Return([]biz.SkillTemplate{skillSample}, nil).AnyTimes()
	if rec := do(http.MethodGet, "/api/v1/skills", ""); rec.Code != http.StatusOK {
		t.Fatalf("listSkills = %d %s", rec.Code, rec.Body.String())
	}
	skillRepo.EXPECT().CreateSkill(gomock.Any(), principal.UserID, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, s biz.SkillTemplate, _ biz.OutboxEvent) (biz.SkillTemplate, error) {
			s.ID = skillID
			return s, nil
		})
	importRec := httptest.NewRecorder()
	handler.ServeHTTP(importRec, makeMultipartFileRequest(t, http.MethodPost, "/api/v1/skills/import", "file", "skill.zip", makeTestSkillZip(t)))
	if importRec.Code != http.StatusCreated {
		t.Fatalf("importSkillPackage = %d %s", importRec.Code, importRec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/skills/"+skillID.String()+"/bundle", ""); rec.Code != http.StatusOK {
		t.Fatalf("getSkillBundle = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/skills/"+skillID.String()+"/bundle/file?path=SKILL.md", ""); rec.Code != http.StatusOK {
		t.Fatalf("readSkillBundleFile = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPut, "/api/v1/skills/"+skillID.String()+"/bundle/execution", `{"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("setSkillBundleExecution = %d %s", rec.Code, rec.Body.String())
	}
	skillRepo.EXPECT().DeleteSkill(gomock.Any(), principal.UserID, skillID, gomock.Any()).Return(nil)
	if rec := do(http.MethodDelete, "/api/v1/skills/"+skillID.String(), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("deleteSkill = %d %s", rec.Code, rec.Body.String())
	}

	// 3. MCP CRUD + test + tools
	cipher.EXPECT().Seal([]byte("token")).Return([]byte("enc"), "v1", nil)
	mcpRepo.EXPECT().CreateMCP(gomock.Any(), principal.UserID, gomock.Any(), gomock.Any(), gomock.Any()).Return(mcpProber.mcp, nil)
	if rec := do(http.MethodPost, "/api/v1/mcps", `{"name":"docs","endpoint":"https://mcp.example.com","auth_type":"bearer","credentials":"token","risk_level":"low","status":"enabled"}`); rec.Code != http.StatusCreated {
		t.Fatalf("createMCP = %d %s", rec.Code, rec.Body.String())
	}
	mcpRepo.EXPECT().GetMCP(gomock.Any(), mcpID).Return(mcpProber.mcp, nil).AnyTimes()
	mcpRepo.EXPECT().UpdateMCP(gomock.Any(), principal.UserID, gomock.Any(), gomock.Any(), gomock.Any()).Return(mcpProber.mcp, nil)
	if rec := do(http.MethodPut, "/api/v1/mcps/"+mcpID.String(), `{"name":"docs","endpoint":"https://mcp.example.com","auth_type":"bearer","risk_level":"low","status":"enabled"}`); rec.Code != http.StatusOK {
		t.Fatalf("updateMCP = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/mcps/"+mcpID.String()+"/test", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tool_count":1`) {
		t.Fatalf("testMCP = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/mcps/"+mcpID.String()+"/tools", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"search"`) {
		t.Fatalf("listMCPTools = %d %s", rec.Code, rec.Body.String())
	}
	mcpRepo.EXPECT().DeleteMCP(gomock.Any(), principal.UserID, mcpID, gomock.Any()).Return(nil)
	if rec := do(http.MethodDelete, "/api/v1/mcps/"+mcpID.String(), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("deleteMCP = %d %s", rec.Code, rec.Body.String())
	}

	// 4. BuiltinTools, UpdateAgent, DeleteAgent, UserSkillSynthesisRuns
	if rec := do(http.MethodGet, "/api/v1/builtin-tools", ""); rec.Code != http.StatusOK {
		t.Fatalf("listBuiltinTools = %d %s", rec.Code, rec.Body.String())
	}
	agentID := uuid.New()
	agentDraft := biz.Agent{ID: agentID, UserID: principal.UserID, Name: "bot", Mode: biz.AgentModeReact, Version: 1, Status: biz.AgentDraft}
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(agentDraft, nil)
	agentRepo.EXPECT().UpdateAgent(gomock.Any(), gomock.Any(), gomock.Any()).Return(agentDraft, nil)
	if rec := do(http.MethodPut, "/api/v1/agents/"+agentID.String(), `{"name":"bot","mode":"react","description":"updated"}`); rec.Code != http.StatusOK {
		t.Fatalf("updateAgent = %d %s", rec.Code, rec.Body.String())
	}
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(agentDraft, nil)
	agentRepo.EXPECT().DeleteAgent(gomock.Any(), principal.UserID, agentID, gomock.Any()).Return(nil)
	if rec := do(http.MethodDelete, "/api/v1/agents/"+agentID.String(), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("deleteAgent = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/user-skill-synthesis/runs?limit=5", ""); rec.Code != http.StatusOK {
		t.Fatalf("listUserSkillSynthesisRuns = %d %s", rec.Code, rec.Body.String())
	}

	// 5. Error mapper branches (grpcError, writeAuthError, writeIdempotencyError, NewHTTPServerWithLimits)
	for _, tc := range []struct {
		err  error
		want codes.Code
	}{
		{biz.ErrInvalidConfig, codes.InvalidArgument},
		{biz.ErrForbidden, codes.PermissionDenied},
		{biz.ErrResourceNotFound, codes.NotFound},
		{biz.ErrResourceConflict, codes.Aborted},
		{biz.ErrQuotaExceeded, codes.ResourceExhausted},
		{errors.New("boom"), codes.Internal},
	} {
		if got := status.Code(grpcError(tc.err)); got != tc.want {
			t.Fatalf("grpcError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
	for _, err := range []error{
		service.ErrInvalidCredentials, service.ErrRefreshTokenInProgress, biz.ErrUserAlreadyExists,
		biz.ErrForbidden, service.ErrRegistrationDisabled, biz.ErrUserNotFound,
		biz.ErrPasswordResetInvalid, biz.ErrPasswordResetUnavailable, biz.ErrInvalidConfig,
		auth.ErrWeakPassword, errors.New("other"),
	} {
		rec := httptest.NewRecorder()
		writeAuthError(rec, err)
		if rec.Code < 400 {
			t.Fatalf("writeAuthError(%v) code = %d", err, rec.Code)
		}
	}
	for _, err := range []error{
		biz.ErrIdempotencyConflict, biz.ErrForbidden, biz.ErrInvalidConfig, errors.New("other"),
	} {
		rec := httptest.NewRecorder()
		writeIdempotencyError(rec, err)
		if rec.Code < 400 {
			t.Fatalf("writeIdempotencyError(%v) code = %d", err, rec.Code)
		}
	}
	var tlsServerCfg config.ServerConfig
	tlsServerCfg.HTTP.Address = "127.0.0.1:0"
	tlsServerCfg.HTTP.TLS = config.HTTPTLSConfig{Enabled: true, CertFile: "/no", KeyFile: "/no"}
	if _, err := NewHTTPServerWithLimits(tlsServerCfg, fstest.MapFS{"index.html": {Data: []byte("ok")}}, authStub, nil, APILimiters{}, platform); err == nil {
		t.Fatal("expected TLS error from NewHTTPServerWithLimits")
	}
	var plainServerCfg config.ServerConfig
	plainServerCfg.HTTP.Address = "127.0.0.1:0"
	if srv, err := NewHTTPServerWithLimits(plainServerCfg, fstest.MapFS{"index.html": {Data: []byte("ok")}}, authStub, nil, APILimiters{}, platform); err != nil || srv == nil {
		t.Fatalf("NewHTTPServerWithLimits = (%v, %v)", srv, err)
	}
}

type fakeFeishuBotCRUDStore struct {
	biz.FeishuBotRepository
	bot        biz.FeishuBot
	credential biz.ProviderCredential
}

func (f *fakeFeishuBotCRUDStore) CreateFeishuBot(_ context.Context, _ uuid.UUID, bot biz.FeishuBot, cred biz.ProviderCredential, _ biz.OutboxEvent) (biz.FeishuBot, error) {
	if bot.ID == uuid.Nil {
		bot.ID = uuid.New()
	}
	f.bot = bot
	f.credential = cred
	return bot, nil
}
func (f *fakeFeishuBotCRUDStore) UpdateFeishuBot(_ context.Context, _ uuid.UUID, bot biz.FeishuBot, _ *biz.ProviderCredential, _ biz.OutboxEvent) (biz.FeishuBot, error) {
	f.bot = bot
	return bot, nil
}
func (f *fakeFeishuBotCRUDStore) DeleteFeishuBot(_ context.Context, _, _ uuid.UUID, _ biz.OutboxEvent) error {
	return nil
}
func (f *fakeFeishuBotCRUDStore) GetFeishuBot(_ context.Context, _ uuid.UUID) (biz.FeishuBot, error) {
	return f.bot, nil
}
func (f *fakeFeishuBotCRUDStore) GetFeishuBotCredential(_ context.Context, _ uuid.UUID) (biz.FeishuBot, biz.ProviderCredential, error) {
	return f.bot, f.credential, nil
}
func (f *fakeFeishuBotCRUDStore) ListFeishuBots(_ context.Context) ([]biz.FeishuBot, error) {
	return []biz.FeishuBot{f.bot}, nil
}
func (f *fakeFeishuBotCRUDStore) ListFeishuBotsForUser(_ context.Context, _ uuid.UUID) ([]biz.FeishuBot, error) {
	return []biz.FeishuBot{f.bot}, nil
}
func (f *fakeFeishuBotCRUDStore) BindFeishuBot(_ context.Context, _ biz.FeishuBotBinding, _ biz.OutboxEvent) error {
	return nil
}
func (f *fakeFeishuBotCRUDStore) UnbindFeishuBot(_ context.Context, _, _ uuid.UUID, _ biz.OutboxEvent) (int, error) {
	return 1, nil
}

type fakeVectorStatusDeps struct {
	biz.EmbeddingIndexRepository
	providerID uuid.UUID
}

func (f fakeVectorStatusDeps) GetEnabledEmbeddingModel(_ context.Context) (uuid.UUID, string, int, error) {
	return f.providerID, "text-embedding-3-small", 1536, nil
}
func (f fakeVectorStatusDeps) ListIndexes(_ context.Context) ([]biz.EmbeddingIndex, error) {
	return []biz.EmbeddingIndex{{Version: "v1", Status: biz.EmbeddingIndexActive, Model: "text-embedding-3-small", Dimension: 1536}}, nil
}
func (f fakeVectorStatusDeps) GetIndex(_ context.Context, v string) (biz.EmbeddingIndex, error) {
	return biz.EmbeddingIndex{Version: v, Status: biz.EmbeddingIndexActive}, nil
}
func (f fakeVectorStatusDeps) CreateIndex(_ context.Context, idx biz.EmbeddingIndex) (biz.EmbeddingIndex, error) {
	return idx, nil
}
func (f fakeVectorStatusDeps) ActivateIndex(_ context.Context, v string) (biz.EmbeddingIndex, error) {
	return biz.EmbeddingIndex{Version: v, Status: biz.EmbeddingIndexActive}, nil
}
func (f fakeVectorStatusDeps) CountVectors(_ context.Context, _ string) (int64, error) {
	return 10, nil
}
func (f fakeVectorStatusDeps) CountEligibleMessages(_ context.Context) (int64, error) {
	return 10, nil
}
func (f fakeVectorStatusDeps) CountIndexedMessages(_ context.Context, _ string) (int64, error) {
	return 10, nil
}
func (f fakeVectorStatusDeps) GetProvider(_ context.Context, id uuid.UUID) (biz.Provider, error) {
	return biz.Provider{ID: id, Name: "openai", Status: biz.ProviderEnabled}, nil
}

type fakeRemoteModelLister struct{}

func (fakeRemoteModelLister) ListModels(_ context.Context, _, _ string) ([]biz.RemoteModel, error) {
	return []biz.RemoteModel{{ID: "gpt-4o", OwnedBy: "openai"}}, nil
}

type fakeFeishuBotTester struct{}

func (fakeFeishuBotTester) TestBot(_ context.Context, _, _ string) error { return nil }

// TestFeishuBotsMemoryGraphAndGRPCListCoverage 覆盖飞书机器人/绑定、远端模型目录、向量状态、记忆图谱与 gRPC 列表分支。
func TestFeishuBotsMemoryGraphAndGRPCListCoverage(t *testing.T) {
	ctrl := gomock.NewController(t)
	providerRepo := mocks.NewMockProviderRepository(ctrl)
	providerCreds := mocks.NewMockProviderCredentialRepository(ctrl)
	cipher := mocks.NewMockCredentialCipher(ctrl)
	modelRepo := mocks.NewMockModelRepository(ctrl)
	policyRepo := mocks.NewMockPolicyRepository(ctrl)
	agentRepo := mocks.NewMockAgentRepository(ctrl)
	sessionRepo := mocks.NewMockSessionRepository(ctrl)

	principal := biz.Principal{UserID: uuid.New(), Role: biz.RoleAdmin}
	providerID := uuid.New()

	opener := platformCredentialOpenerFunc(func(_ string, b []byte) ([]byte, error) { return b, nil })
	providers, _ := biz.NewProviderService(providerRepo, cipher)
	providers.WithRemoteModelCatalog(providerCreds, opener, fakeRemoteModelLister{})
	models, _ := biz.NewModelService(modelRepo)
	policies, _ := biz.NewPolicyService(policyRepo)
	agents, _ := biz.NewAgentService(agentRepo, biz.QuotaLimits{})
	sessions, _ := biz.NewSessionService(sessionRepo, biz.QuotaLimits{})

	botSecretJSON, _ := json.Marshal(biz.FeishuBotSecret{AppSecret: "sec_1", VerificationToken: "tok_1"})
	botStore := &fakeFeishuBotCRUDStore{
		credential: biz.ProviderCredential{KeyVersion: "v1", Encrypted: botSecretJSON},
	}
	feishuBots, err := biz.NewFeishuBotService(botStore, cipher, opener)
	if err != nil {
		t.Fatal(err)
	}
	feishuBots.WithTester(fakeFeishuBotTester{})
	feishuBotBindings, err := biz.NewFeishuBotBindingService(botStore, botStore, agentRepo)
	if err != nil {
		t.Fatal(err)
	}

	vectorDeps := fakeVectorStatusDeps{providerID: providerID}
	vectorSvc, err := biz.NewVectorStatusService(vectorDeps, vectorDeps, vectorDeps, true)
	if err != nil {
		t.Fatal(err)
	}
	graphSvc, err := biz.NewMemoryGraphService(
		sessionRepo,
		&fakeAccountSummaryRepository{},
		&fakeAccountFactRepository{},
		&fakeAccountVectorRepository{},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	userSkillStore := &fakeFullUserSkillStore{
		skills: []biz.UserSkill{{ID: uuid.New(), UserID: principal.UserID, Name: "s1", Status: biz.UserSkillPublished, Origin: biz.UserSkillOriginManual}},
	}
	userSkills, _ := biz.NewUserSkillService(userSkillStore)

	verifier, _ := feishu.NewVerifier(feishu.VerifierConfig{VerificationToken: "verify-token"})
	ingest, _ := biz.NewFeishuIngestService(verifier, serverFeishuEventStore{}, serverFeishuEnqueuer{}, biz.FeishuIngestConfig{MaxBodyBytes: 1024})

	platform, _ := service.NewPlatformService(providers, models, policies, &biz.SkillService{}, &biz.MCPService{}, agents, sessions, &biz.RunService{}, &biz.IdempotencyService{})
	platform.UserSkills = userSkills
	platform.WithFeishuBots(feishuBots, feishuBotBindings).WithVectorStatus(vectorSvc).WithMemoryGraph(graphSvc).WithFeishuIngest(ingest)

	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("Harness")}}, &fakeAuthApplication{principal: principal}, nil, platform)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer access")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Feishu bot CRUD + test + options + bind/unbind
	cipher.EXPECT().Seal(gomock.Any()).Return(botSecretJSON, "v1", nil)
	if rec := do(http.MethodPost, "/api/v1/admin/feishu-bots", `{"name":"ops-bot","app_id":"cli_ops","app_secret":"sec_1","verification_token":"tok_1","bot_open_id":"ou_ops","status":"enabled"}`); rec.Code != http.StatusCreated {
		t.Fatalf("createFeishuBot = %d %s", rec.Code, rec.Body.String())
	}
	botID := botStore.bot.ID
	if rec := do(http.MethodPut, "/api/v1/admin/feishu-bots/"+botID.String(), `{"name":"ops-bot-2","app_id":"cli_ops","bot_open_id":"ou_ops","status":"enabled"}`); rec.Code != http.StatusOK {
		t.Fatalf("updateFeishuBot = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/admin/feishu-bots/"+botID.String()+"/test", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("testFeishuBot = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/feishu/bots", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ops-bot-2") {
		t.Fatalf("listFeishuBotOptions = %d %s", rec.Code, rec.Body.String())
	}
	agentID := uuid.New()
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(biz.Agent{ID: agentID, UserID: principal.UserID, Status: biz.AgentPublished, Mode: biz.AgentModeReact}, nil).Times(2)
	if rec := do(http.MethodPost, "/api/v1/agents/"+agentID.String()+"/feishu-bot", `{"bot_id":"`+botID.String()+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("bindFeishuBot = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodDelete, "/api/v1/agents/"+agentID.String()+"/feishu-bot", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("unbindFeishuBot = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodDelete, "/api/v1/admin/feishu-bots/"+botID.String(), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("deleteFeishuBot = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Remote models, vector status, memory graph
	providerCreds.EXPECT().GetProviderCredential(gomock.Any(), providerID).Return(
		biz.Provider{ID: providerID, Name: "openai", BaseURL: "https://api.example.com", Status: biz.ProviderEnabled},
		biz.ProviderCredential{KeyVersion: "v1", Encrypted: []byte("sk-live")}, nil,
	)
	if rec := do(http.MethodGet, "/api/v1/providers/"+providerID.String()+"/models", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gpt-4o") {
		t.Fatalf("listRemoteModels = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/memory/vector-status", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "text-embedding-3-small") {
		t.Fatalf("vectorStatus = %d %s", rec.Code, rec.Body.String())
	}
	sessionRepo.EXPECT().ListSessions(gomock.Any(), principal.UserID, gomock.Any(), "").Return(biz.Page[biz.Session]{}, nil)
	if rec := do(http.MethodGet, "/api/v1/memory/graph", ""); rec.Code != http.StatusOK {
		t.Fatalf("memoryGraph = %d %s", rec.Code, rec.Body.String())
	}

	// 3. Feishu botID route error branches & gRPC ListUserSkills
	if rec := do(http.MethodPost, "/api/v1/feishu/events/not-a-uuid", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("invalid botID feishu event = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/feishu/events", `{not-json`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid json feishu event = %d %s", rec.Code, rec.Body.String())
	}
	grpcSrv := &platformGRPCServer{platform: platform}
	adminCtx := biz.WithPrincipal(context.Background(), principal)
	if resp, err := grpcSrv.ListUserSkills(adminCtx, &harnessv1.ListUserSkillsRequest{Limit: 10}); err != nil || len(resp.GetItems()) != 1 {
		t.Fatalf("ListUserSkills gRPC = (%v, %v)", resp, err)
	}
}
