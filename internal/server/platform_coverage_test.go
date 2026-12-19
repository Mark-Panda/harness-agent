package server

import (
	"archive/zip"
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/service"
	"github.com/Mark-Panda/harness-agent/internal/service/mocks"
	"github.com/Mark-Panda/harness-agent/pkg/skillpkg"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"
)

type fakeAttachmentRepo struct {
	attachment biz.Attachment
	data       []byte
	items      []biz.Attachment
	err        error
}

func (f *fakeAttachmentRepo) Create(_ context.Context, att biz.Attachment, data []byte, _ string) (biz.Attachment, error) {
	if f.err != nil {
		return biz.Attachment{}, f.err
	}
	if att.ID == uuid.Nil {
		att.ID = uuid.New()
	}
	f.attachment = att
	f.data = append([]byte(nil), data...)
	f.items = []biz.Attachment{att}
	return att, nil
}
func (f *fakeAttachmentRepo) Get(_ context.Context, _, _ uuid.UUID) (biz.Attachment, error) {
	return f.attachment, f.err
}
func (f *fakeAttachmentRepo) Open(_ context.Context, _, _ uuid.UUID) (biz.Attachment, []byte, error) {
	return f.attachment, f.data, f.err
}
func (f *fakeAttachmentRepo) ListBySession(_ context.Context, _, _ uuid.UUID) ([]biz.Attachment, error) {
	return f.items, f.err
}
func (f *fakeAttachmentRepo) ListTextContexts(_ context.Context, _, _ uuid.UUID) ([]biz.AttachmentText, error) {
	return nil, f.err
}
func (f *fakeAttachmentRepo) Validate(_ context.Context, _, _ uuid.UUID, _ []uuid.UUID) error {
	return f.err
}
func (f *fakeAttachmentRepo) AttachToMessage(_ context.Context, _, _, _ uuid.UUID, _ []uuid.UUID) error {
	return f.err
}
func (f *fakeAttachmentRepo) CountBySession(_ context.Context, _, _ uuid.UUID) (int64, error) {
	return int64(len(f.items)), f.err
}
func (f *fakeAttachmentRepo) DeleteUnbound(_ context.Context, _, _ uuid.UUID) error {
	return f.err
}

func makeTestSkillZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("---\nname: zip-skill\ndescription: imported skill\n---\nAlways answer concisely.\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeMultipartFileRequest(t *testing.T, method, path, field, filename string, data []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if field != "" {
		fw, err := mw.CreateFormFile(field, filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(data)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer access")
	return req
}

// TestPlatformAgentAttachmentAndUserSkillEndpoints 覆盖 Agent 生命周期、附件、用户技能包与辅助响应函数。
func TestPlatformAgentAttachmentAndUserSkillEndpoints(t *testing.T) {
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
	userSkillStore := &fakeFullUserSkillStore{
		files: []biz.SkillBundleFile{{Path: "SKILL.md", MIME: "text/markdown", SizeBytes: 12, SHA256: "abc", Content: []byte("# hello")}},
		file:  biz.SkillBundleFile{Path: "SKILL.md", MIME: "text/markdown", SizeBytes: 12, SHA256: "abc", Content: []byte("# hello")},
		settings: biz.UserSkillSynthesisSettings{
			Enabled: true,
		},
	}
	userSkills, _ := biz.NewUserSkillService(userSkillStore)
	userSkills.WithBundles(userSkillStore).WithSynthesisSettings(userSkillStore, policyRepo).WithSynthesisRuns(userSkillStore).WithSynthesisTrigger(userSkillStore)

	attRepo := &fakeAttachmentRepo{}
	attSvc, err := biz.NewAttachmentService(sessionRepo, attRepo)
	if err != nil {
		t.Fatal(err)
	}

	platform, _ := service.NewPlatformService(providers, models, policies, &biz.SkillService{}, &biz.MCPService{}, agents, sessions, &biz.RunService{}, &biz.IdempotencyService{})
	platform.UserSkills = userSkills
	platform.WithAttachments(attSvc)

	principal := biz.Principal{UserID: uuid.New(), Role: biz.RoleAdmin}
	authStub := &fakeAuthApplication{principal: principal}
	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("Harness")}}, authStub, nil, platform)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer access")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Agent snapshot revisions, unpublish, archive, admin list & admin delete
	agentID := uuid.New()
	revID := uuid.New()
	now := time.Now().UTC()
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(biz.Agent{ID: agentID, UserID: principal.UserID}, nil)
	agentRepo.EXPECT().ListAgentSnapshotRevisions(gomock.Any(), principal.UserID, agentID, 10).Return([]biz.AgentSnapshotRevision{{ID: revID, AgentID: agentID, CreatedAt: now}}, nil)
	if rec := do(http.MethodGet, "/api/v1/agents/"+agentID.String()+"/snapshot-revisions?limit=10", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), revID.String()) {
		t.Fatalf("listAgentSnapshotRevisions = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/agents/"+agentID.String()+"/snapshot-revisions/bad-id/restore", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("restoreAgentSnapshotRevision bad id = %d", rec.Code)
	}
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(biz.Agent{ID: agentID, UserID: principal.UserID, Status: biz.AgentPublished, Mode: biz.AgentModeReact}, nil).Times(2)
	agentRepo.EXPECT().GetAgentSnapshotRevision(gomock.Any(), principal.UserID, agentID, revID).Return(biz.AgentSnapshotRevision{ID: revID, AgentID: agentID, ConfigSnapshot: map[string]any{"mode": "react"}}, nil)
	agentRepo.EXPECT().RestoreAgentSnapshot(gomock.Any(), principal.UserID, agentID, gomock.Any(), gomock.Any()).Return(nil)
	if rec := do(http.MethodPost, "/api/v1/agents/"+agentID.String()+"/snapshot-revisions/"+revID.String()+"/restore", ""); rec.Code != http.StatusOK {
		t.Fatalf("restoreAgentSnapshotRevision = %d %s", rec.Code, rec.Body.String())
	}
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(biz.Agent{ID: agentID, UserID: principal.UserID, Status: biz.AgentPublished, Mode: biz.AgentModeReact}, nil)
	agentRepo.EXPECT().UpdateAgentStatus(gomock.Any(), principal.UserID, agentID, biz.AgentPublished, biz.AgentDraft, true, gomock.Any()).Return(nil)
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(biz.Agent{ID: agentID, UserID: principal.UserID, Status: biz.AgentDraft, Mode: biz.AgentModeReact}, nil)
	if rec := do(http.MethodPost, "/api/v1/agents/"+agentID.String()+"/unpublish", ""); rec.Code != http.StatusOK {
		t.Fatalf("unpublishAgent = %d %s", rec.Code, rec.Body.String())
	}
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(biz.Agent{ID: agentID, UserID: principal.UserID, Status: biz.AgentPublished, Mode: biz.AgentModeReact}, nil)
	agentRepo.EXPECT().UpdateAgentStatus(gomock.Any(), principal.UserID, agentID, biz.AgentPublished, biz.AgentArchived, false, gomock.Any()).Return(nil)
	agentRepo.EXPECT().GetAgent(gomock.Any(), principal.UserID, agentID).Return(biz.Agent{ID: agentID, UserID: principal.UserID, Status: biz.AgentArchived, Mode: biz.AgentModeReact}, nil)
	if rec := do(http.MethodPost, "/api/v1/agents/"+agentID.String()+"/archive", ""); rec.Code != http.StatusOK {
		t.Fatalf("archiveAgent = %d %s", rec.Code, rec.Body.String())
	}
	agentRepo.EXPECT().ListAllAgents(gomock.Any(), gomock.Any(), 20, "").Return(biz.Page[biz.AdminAgent]{
		Items: []biz.AdminAgent{{
			Agent:    biz.Agent{ID: agentID, UserID: principal.UserID, Name: "bot", Mode: biz.AgentModeReact, Status: biz.AgentPublished},
			Username: "admin",
		}},
	}, nil)
	if rec := do(http.MethodGet, "/api/v1/admin/agents?status=published&user_id="+principal.UserID.String(), ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "admin") {
		t.Fatalf("listAdminAgents = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/admin/agents?user_id=bad", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("listAdminAgents bad user_id = %d", rec.Code)
	}
	agentRepo.EXPECT().GetAgentAdmin(gomock.Any(), agentID).Return(biz.Agent{ID: agentID, UserID: principal.UserID, Name: "bot", Status: biz.AgentDraft}, nil)
	agentRepo.EXPECT().DeleteAgentAdmin(gomock.Any(), principal.UserID, agentID, gomock.Any()).Return(nil)
	if rec := do(http.MethodDelete, "/api/v1/admin/agents/"+agentID.String(), `{"reason":"cleanup"}`); rec.Code != http.StatusOK {
		t.Fatalf("adminDeleteAgent = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Attachments upload / list / get / download / delete + error branches
	sessionID := uuid.New()
	sessionRepo.EXPECT().GetSession(gomock.Any(), principal.UserID, sessionID).Return(biz.Session{ID: sessionID, UserID: principal.UserID, Status: biz.SessionActive}, nil)
	uploadReq := makeMultipartFileRequest(t, http.MethodPost, "/api/v1/sessions/"+sessionID.String()+"/attachments", "file", "notes.txt", []byte("hello attachment"))
	uploadRec := httptest.NewRecorder()
	handler.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusCreated || !strings.Contains(uploadRec.Body.String(), "notes.txt") {
		t.Fatalf("uploadAttachment = %d %s", uploadRec.Code, uploadRec.Body.String())
	}
	attID := attRepo.attachment.ID
	// Missing file field
	missingFileRec := httptest.NewRecorder()
	handler.ServeHTTP(missingFileRec, makeMultipartFileRequest(t, http.MethodPost, "/api/v1/sessions/"+sessionID.String()+"/attachments", "", "", nil))
	if missingFileRec.Code != http.StatusBadRequest {
		t.Fatalf("uploadAttachment missing file = %d", missingFileRec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/sessions/"+sessionID.String()+"/attachments", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "notes.txt") {
		t.Fatalf("listAttachments = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/attachments/"+attID.String(), ""); rec.Code != http.StatusOK {
		t.Fatalf("getAttachment = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/attachments/"+attID.String()+"/download", ""); rec.Code != http.StatusOK || rec.Body.String() != "hello attachment" {
		t.Fatalf("downloadAttachment = %d %q", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodDelete, "/api/v1/attachments/"+attID.String(), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("deleteAttachment = %d %s", rec.Code, rec.Body.String())
	}

	// 3. UserSkills CRUD, Revisions, Bundle, Execution, Import, Trigger
	if rec := do(http.MethodPost, "/api/v1/user-skills", `{"name":"my-skill","description":"desc","prompt_template":"do it"}`); rec.Code != http.StatusCreated {
		t.Fatalf("createUserSkill = %d %s", rec.Code, rec.Body.String())
	}
	skillID := userSkillStore.skill.ID
	userSkillStore.skill.Origin = biz.UserSkillOriginAuto
	userSkillStore.skill.Status = biz.UserSkillAutoGenerated
	userSkillStore.skill.Bundle = biz.SkillBundleInfo{Format: "skill-bundle/v1", Entrypoint: "SKILL.md", FileCount: 1, TotalBytes: 12, HasScripts: true, Digest: "abc"}
	userSkillStore.skills = []biz.UserSkill{userSkillStore.skill}
	userSkillStore.revisions = []biz.UserSkillRevision{{ID: revID, SkillID: skillID, Version: 1, Description: "desc", PromptTemplate: "do it", Parameters: map[string]any{}, Confidence: 0.9, CreatedAt: now}}
	userSkillStore.revision = userSkillStore.revisions[0]

	if rec := do(http.MethodPut, "/api/v1/user-skills/"+skillID.String(), `{"description":"desc2","prompt_template":"do it 2"}`); rec.Code != http.StatusOK {
		t.Fatalf("updateUserSkill = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/user-skills/"+skillID.String(), ""); rec.Code != http.StatusOK {
		t.Fatalf("getUserSkill = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/user-skills?limit=10", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "my-skill") {
		t.Fatalf("listUserSkills = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/user-skills/"+skillID.String()+"/revisions?limit=5", ""); rec.Code != http.StatusOK {
		t.Fatalf("listUserSkillRevisions = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/user-skills/"+skillID.String()+"/revisions/"+revID.String()+"/restore", ""); rec.Code != http.StatusOK {
		t.Fatalf("restoreUserSkillRevision(draft) = %d %s", rec.Code, rec.Body.String())
	}
	// 已发布技能恢复历史快照时，自动刷新所有绑定该技能的助手快照。
	userSkillStore.skill.Status = biz.UserSkillPublished
	agentRepo.EXPECT().RefreshUserSkillOnBoundAgents(gomock.Any(), principal.UserID, gomock.Any(), gomock.Any()).Return(nil)
	if rec := do(http.MethodPost, "/api/v1/user-skills/"+skillID.String()+"/revisions/"+revID.String()+"/restore", ""); rec.Code != http.StatusOK {
		t.Fatalf("restoreUserSkillRevision(published) = %d %s", rec.Code, rec.Body.String())
	}
	userSkillStore.skill.Bundle = biz.SkillBundleInfo{Format: "skill-bundle/v1", Entrypoint: "SKILL.md", FileCount: 1, TotalBytes: 12, HasScripts: true, Digest: "abc"}
	if rec := do(http.MethodPost, "/api/v1/user-skills/"+skillID.String()+"/publish", ""); rec.Code != http.StatusOK {
		t.Fatalf("publishUserSkill = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/user-skills/"+skillID.String()+"/disable", ""); rec.Code != http.StatusOK {
		t.Fatalf("disableUserSkill = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/user-skills/"+skillID.String()+"/bundle", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "SKILL.md") {
		t.Fatalf("getUserSkillBundle = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/user-skills/"+skillID.String()+"/bundle/file?path=SKILL.md", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "# hello") {
		t.Fatalf("readUserSkillBundleFile = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPut, "/api/v1/user-skills/"+skillID.String()+"/bundle/execution", `{"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("setUserSkillBundleExecution = %d %s", rec.Code, rec.Body.String())
	}
	importReq := makeMultipartFileRequest(t, http.MethodPost, "/api/v1/user-skills/import", "file", "skill.zip", makeTestSkillZip(t))
	importRec := httptest.NewRecorder()
	handler.ServeHTTP(importRec, importReq)
	if importRec.Code != http.StatusCreated || !strings.Contains(importRec.Body.String(), "zip-skill") {
		t.Fatalf("importUserSkillPackage = %d %s", importRec.Code, importRec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/user-skill-synthesis/trigger", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("triggerUserSkillSynthesis = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodDelete, "/api/v1/user-skills/"+skillID.String(), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("deleteUserSkill = %d %s", rec.Code, rec.Body.String())
	}

	// 4. Helper converter & appendMessage/listMessages with attachments + error branches
	msgID := uuid.New()
	attRepo.items = []biz.Attachment{{ID: attID, SessionID: sessionID, MessageID: &msgID, FileName: "notes.txt", MimeType: "text/plain"}}
	sessionRepo.EXPECT().GetSession(gomock.Any(), principal.UserID, sessionID).Return(biz.Session{ID: sessionID, UserID: principal.UserID, Status: biz.SessionActive}, nil).Times(2)
	sessionRepo.EXPECT().AppendMessage(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, m biz.Message, _ biz.OutboxEvent) (biz.Message, error) { m.ID = msgID; return m, nil })
	if rec := do(http.MethodPost, "/api/v1/sessions/"+sessionID.String()+"/messages", `{"content":"see attached","attachment_ids":["`+attID.String()+`"]}`); rec.Code != http.StatusCreated {
		t.Fatalf("appendMessage with attachment = %d %s", rec.Code, rec.Body.String())
	}
	sessionRepo.EXPECT().ListMessages(gomock.Any(), principal.UserID, sessionID, 20, "").Return(biz.Page[biz.Message]{
		Items: []biz.Message{{ID: msgID, SessionID: sessionID, Role: biz.MessageUser, Content: "see attached"}},
	}, nil)
	if rec := do(http.MethodGet, "/api/v1/sessions/"+sessionID.String()+"/messages", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "notes.txt") {
		t.Fatalf("listMessages with attachment = %d %s", rec.Code, rec.Body.String())
	}

	// readSkillArchive invalid multipart & missing file
	if rec := do(http.MethodPost, "/api/v1/user-skills/import", "not-multipart"); rec.Code != http.StatusBadRequest {
		t.Fatalf("import invalid multipart = %d", rec.Code)
	}
	missingZipRec := httptest.NewRecorder()
	handler.ServeHTTP(missingZipRec, makeMultipartFileRequest(t, http.MethodPost, "/api/v1/user-skills/import", "", "", nil))
	if missingZipRec.Code != http.StatusBadRequest {
		t.Fatalf("import missing file = %d", missingZipRec.Code)
	}

	// Attachments nil returns attachments_unavailable on all attachment routes
	platform.Attachments = nil
	if rec := do(http.MethodPost, "/api/v1/sessions/"+sessionID.String()+"/messages", `{"content":"x","attachment_ids":["`+attID.String()+`"]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("appendMessage attachments unavailable = %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/sessions/"+sessionID.String()+"/attachments", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("uploadAttachment unavailable = %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/sessions/"+sessionID.String()+"/attachments", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("listAttachments unavailable = %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/attachments/"+attID.String(), ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("getAttachment unavailable = %d", rec.Code)
	}
	if rec := do(http.MethodDelete, "/api/v1/attachments/"+attID.String(), ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("deleteAttachment unavailable = %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/attachments/"+attID.String()+"/download", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("downloadAttachment unavailable = %d", rec.Code)
	}

	// writePlatformError all branches
	for _, err := range []error{
		biz.ErrForbidden, biz.ErrQuotaExceeded, biz.ErrBudgetExceeded,
		biz.ErrResourceNotFound, biz.ErrResourceConflict,
		biz.ErrSkillSynthesisDisabled, biz.ErrSkillSynthesisInProgress,
		biz.ErrInvalidConfig, skillpkg.ErrInvalidPackage,
		biz.ErrSkillBundleNotFound, biz.ErrSkillBundleUnsupported,
		context.DeadlineExceeded, context.Canceled,
	} {
		rec := httptest.NewRecorder()
		writePlatformError(rec, err)
		if rec.Code < 400 {
			t.Fatalf("writePlatformError(%v) = %d", err, rec.Code)
		}
	}

	// SignalShutdown 幂等关闭通知通道，测试结束前恢复以便其他用例不受影响。
	sseShutdown.mu.Lock()
	origCh, origClosed := sseShutdown.ch, sseShutdown.closed
	sseShutdown.ch = make(chan struct{})
	sseShutdown.closed = false
	sseShutdown.mu.Unlock()
	t.Cleanup(func() {
		sseShutdown.mu.Lock()
		sseShutdown.ch, sseShutdown.closed = origCh, origClosed
		sseShutdown.mu.Unlock()
	})
	SignalShutdown()
	SignalShutdown()
	select {
	case <-sseShutdownChannel():
	default:
		t.Fatal("expected sseShutdownChannel to be closed after SignalShutdown")
	}

	_ = mcpInput(mcpRequest{Name: "m", Endpoint: "https://mcp.example", AuthType: "bearer", RiskLevel: "low", Status: "enabled"})
	_ = skillResponse(biz.SkillTemplate{ID: uuid.New(), Name: "s", Version: 1})
	_ = feishuBotInput(feishuBotRequest{Name: "b", AppID: "cli_1", Status: "enabled"})
	_ = feishuBotOptionResponse(biz.FeishuBotOption{ID: uuid.New(), Name: "b", BotOpenID: "ou_1", Status: biz.FeishuBotEnabled, Available: true})
}
