package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/service"
	"github.com/Mark-Panda/harness-agent/internal/service/mocks"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"
)

type rbacFeishuRepo struct {
	biz.FeishuBotRepository
	bots []biz.FeishuBot
}

func (r *rbacFeishuRepo) ListFeishuBots(context.Context) ([]biz.FeishuBot, error) {
	return r.bots, nil
}

func (r *rbacFeishuRepo) ListFeishuBotsForUser(_ context.Context, userID uuid.UUID) ([]biz.FeishuBot, error) {
	out := make([]biz.FeishuBot, 0)
	for _, bot := range r.bots {
		if bot.OwnerUserID == userID {
			out = append(out, bot)
		}
	}
	return out, nil
}

func TestTenantCatalogRoutesAndFeishuAdminSeparation(t *testing.T) {
	ctrl := gomock.NewController(t)
	policyRepo := mocks.NewMockPolicyRepository(ctrl)
	skillRepo := mocks.NewMockSkillRepository(ctrl)
	mcpRepo := mocks.NewMockMCPRepository(ctrl)
	agentRepo := mocks.NewMockAgentRepository(ctrl)

	policies, _ := biz.NewPolicyService(policyRepo)
	skills, _ := biz.NewSkillService(skillRepo)
	mcps, _ := biz.NewMCPService(mcpRepo, mocks.NewMockCredentialCipher(ctrl))
	agents, _ := biz.NewAgentService(agentRepo, biz.QuotaLimits{MaxAgentsPerUser: 50, MaxSessionsPerUser: 200})

	admin := biz.Principal{UserID: uuid.New(), Role: biz.RoleAdmin}
	user := biz.Principal{UserID: uuid.New(), Role: biz.RoleUser}
	feishuRepo := &rbacFeishuRepo{
		bots: []biz.FeishuBot{
			{ID: uuid.New(), Name: "admin-bot", AppID: "cli_a", OwnerUserID: admin.UserID, Status: biz.FeishuBotEnabled},
			{ID: uuid.New(), Name: "user-bot", AppID: "cli_u", OwnerUserID: user.UserID, Status: biz.FeishuBotEnabled},
		},
	}
	feishuBots, err := biz.NewFeishuBotService(feishuRepo, mocks.NewMockCredentialCipher(ctrl), platformCredentialOpenerFunc(func(_ string, raw []byte) ([]byte, error) {
		return raw, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	idempotency, _ := biz.NewIdempotencyService(newMemoryIdempotencyRepository())

	platform := &service.PlatformService{
		Policies: policies, Skills: skills, MCPs: mcps, Agents: agents,
		Idempotency: idempotency, FeishuBots: feishuBots, FeishuBotBindings: &biz.FeishuBotBindingService{},
	}
	authApp := &fakeAuthApplication{principal: user}
	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("Harness")}}, authApp, nil, platform)

	// 1. 普通用户可读 /api/v1/catalog/*，仅看到已发布/已启用项且不泄露敏感字段。
	policyRepo.EXPECT().ListPolicies(gomock.Any()).Return([]biz.ModelPolicy{
		{ID: uuid.New(), Name: "pub-policy", Version: 1, Status: biz.PolicyPublished, MinContextTokens: 1_000_000},
		{ID: uuid.New(), Name: "draft-policy", Version: 1, Status: biz.PolicyDraft, MinContextTokens: 1_000_000},
	}, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/catalog/model-policies", nil)
	req.Header.Set("Authorization", "Bearer tok")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pub-policy") || strings.Contains(rec.Body.String(), "draft-policy") {
		t.Fatalf("catalog policies = %d %s", rec.Code, rec.Body.String())
	}

	skillRepo.EXPECT().ListSkills(gomock.Any()).Return([]biz.SkillTemplate{
		{ID: uuid.New(), Name: "pub-skill", Version: 1, Description: "desc", PromptTemplate: "SECRET_PROMPT_BODY", Status: biz.SkillPublished},
		{ID: uuid.New(), Name: "draft-skill", Version: 1, Status: biz.SkillDraft},
	}, nil)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/catalog/skills", nil)
	req.Header.Set("Authorization", "Bearer tok")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pub-skill") || strings.Contains(rec.Body.String(), "draft-skill") || strings.Contains(rec.Body.String(), "SECRET_PROMPT_BODY") {
		t.Fatalf("catalog skills = %d %s", rec.Code, rec.Body.String())
	}

	mcpRepo.EXPECT().ListMCPs(gomock.Any()).Return([]biz.MCP{
		{ID: uuid.New(), Name: "enabled-mcp", Endpoint: "http://10.0.0.5:8080/mcp", AuthType: "bearer", Status: string(biz.MCPEnabled)},
		{ID: uuid.New(), Name: "disabled-mcp", Endpoint: "http://10.0.0.6:8080/mcp", Status: string(biz.MCPDisabled)},
	}, nil)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/catalog/mcps", nil)
	req.Header.Set("Authorization", "Bearer tok")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "enabled-mcp") || strings.Contains(rec.Body.String(), "disabled-mcp") || strings.Contains(rec.Body.String(), "10.0.0.5") {
		t.Fatalf("catalog mcps = %d %s", rec.Code, rec.Body.String())
	}

	// 2. 普通用户调用 /api/v1/admin/feishu-bots 必须被 403 拒绝。
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/feishu-bots", nil)
	req.Header.Set("Authorization", "Bearer tok")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("user /api/v1/admin/feishu-bots = %d, want 403", rec.Code)
	}

	// 3. 管理员调用 /api/v1/feishu/my-bots 仅返回本人归属，/api/v1/admin/feishu-bots 返回全部。
	authApp.principal = admin
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/feishu/my-bots", nil)
	req.Header.Set("Authorization", "Bearer tok")
	handler.ServeHTTP(rec, req)
	var myBots struct{ Items []map[string]any }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &myBots) != nil || len(myBots.Items) != 1 || myBots.Items[0]["name"] != "admin-bot" {
		t.Fatalf("admin /api/v1/feishu/my-bots = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/feishu-bots", nil)
	req.Header.Set("Authorization", "Bearer tok")
	handler.ServeHTTP(rec, req)
	var allBots struct{ Items []map[string]any }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &allBots) != nil || len(allBots.Items) != 2 {
		t.Fatalf("admin /api/v1/admin/feishu-bots = %d %s", rec.Code, rec.Body.String())
	}

	// 4. 管理员删除他人助手时记录 reason 到审计事件。
	targetAgent := biz.Agent{ID: uuid.New(), UserID: user.UserID, Name: "target-agent", Status: biz.AgentPublished}
	agentRepo.EXPECT().GetAgentAdmin(gomock.Any(), targetAgent.ID).Return(targetAgent, nil)
	agentRepo.EXPECT().DeleteAgentAdmin(gomock.Any(), admin.UserID, targetAgent.ID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, event biz.OutboxEvent) error {
			if event.Payload["reason"] != "compliance cleanup" {
				t.Fatalf("unexpected admin delete audit payload: %#v", event.Payload)
			}
			return nil
		},
	)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/agents/"+targetAgent.ID.String(), strings.NewReader(`{"reason":"compliance cleanup"}`))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin delete agent = %d %s", rec.Code, rec.Body.String())
	}
}
