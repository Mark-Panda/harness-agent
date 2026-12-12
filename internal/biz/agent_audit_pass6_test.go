package biz

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/google/uuid"
)

func TestRunAttemptBudgetClampsOutputCapByCostAndEnforcesFirstAttempt(t *testing.T) {
	// 1. First attempt (usedCost == 0) must still enforce maxCost when input alone exceeds maxCost.
	budget := newRunAttemptBudget(0, 0, 0, 0.01)
	expensive := model.Candidate{InputPricePerMillion: 1000, OutputPricePerMillion: 1000} // $1 per 1k tokens
	if _, _, err := budget.ReserveAttempt(context.Background(), expensive, 100, 500); !errors.Is(err, react.ErrBudgetExceeded) {
		t.Fatalf("first attempt exceeding maxCost error = %v, want ErrBudgetExceeded", err)
	}

	// 2. When input fits but maxOutputTokens would exceed maxCost, outputCap must be clamped instead of failing.
	budget2 := newRunAttemptBudget(0, 0, 0, 0.05) // $0.05 total
	// inputCost = 10 * 1000 / 1e6 = $0.01; remainingCost = $0.04; outputPrice = $1000/1M -> max 40 output tokens.
	capOut, settle, err := budget2.ReserveAttempt(context.Background(), expensive, 10, 4096)
	if err != nil || capOut != 40 {
		t.Fatalf("clamped ReserveAttempt() = (%d, %v), want (40, nil)", capOut, err)
	}
	_ = settle(nil)
}

func TestAllSiblingWorkersRespectDraining(t *testing.T) {
	BeginDraining()
	defer ResetDraining()
	ctx := context.Background()

	workers := []struct {
		name string
		run  func() (bool, error)
	}{
		{"summary", func() (bool, error) { return (&SummaryWorker{}).ProcessOne(ctx) }},
		{"fact", func() (bool, error) { return (&FactExtractionWorker{}).ProcessOne(ctx) }},
		{"memory_embed", func() (bool, error) { return (&MemoryEmbedWorker{}).ProcessOne(ctx) }},
		{"skill_synthesis", func() (bool, error) { return (&SkillSynthesisWorker{}).ProcessOne(ctx) }},
		{"deletion", func() (bool, error) { return (&DeletionWorker{}).ProcessOne(ctx) }},
		{"feishu_event", func() (bool, error) { return (&FeishuEventWorker{}).ProcessOne(ctx) }},
		{"feishu_reply", func() (bool, error) { return (&FeishuReplyWorker{}).ProcessOne(ctx) }},
	}
	for _, tc := range workers {
		claimed, err := tc.run()
		if err != nil || claimed {
			t.Fatalf("%s ProcessOne while draining = (%v, %v), want (false, nil)", tc.name, claimed, err)
		}
	}
}

type pass6AgentRepo struct {
	AgentRepository
	ownedSkills map[uuid.UUID]UserSkill
	current     Agent
}

func (r *pass6AgentRepo) CountAgents(context.Context, uuid.UUID) (int64, error) { return 0, nil }

func (r *pass6AgentRepo) GetAgent(context.Context, uuid.UUID, uuid.UUID) (Agent, error) {
	return r.current, nil
}

func (r *pass6AgentRepo) ListUserSkillsByIDs(_ context.Context, userID uuid.UUID, ids []uuid.UUID) ([]UserSkill, error) {
	out := make([]UserSkill, 0, len(ids))
	for _, id := range ids {
		if skill, ok := r.ownedSkills[id]; ok && skill.UserID == userID {
			out = append(out, skill)
		}
	}
	return out, nil
}

func TestAgentValidateRejectsCrossTenantUserSkillIDsAndOptOuts(t *testing.T) {
	userA, userB := uuid.New(), uuid.New()
	skillB := uuid.New()
	agentID := uuid.New()
	repo := &pass6AgentRepo{
		ownedSkills: map[uuid.UUID]UserSkill{
			skillB: {ID: skillB, UserID: userB},
		},
		current: Agent{ID: agentID, UserID: userA, Name: "a", Mode: AgentModeReact, Version: 1, Status: AgentDraft},
	}
	svc, err := NewAgentService(repo, QuotaLimits{})
	if err != nil {
		t.Fatal(err)
	}
	principalA := Principal{UserID: userA, Role: RoleUser}

	// Create referencing User B's private skill must fail with ErrInvalidConfig.
	if _, err := svc.Create(context.Background(), principalA, Agent{
		Name: "a", Mode: AgentModeReact, UserSkillIDs: []uuid.UUID{skillB},
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Create with cross-tenant user_skill_id error = %v, want ErrInvalidConfig", err)
	}

	// Update with cross-tenant user_skill_optout must also fail with ErrInvalidConfig.
	if _, err := svc.Update(context.Background(), principalA, Agent{
		ID: agentID, Mode: AgentModeReact, UserSkillOptOuts: []uuid.UUID{skillB},
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Update with cross-tenant user_skill_optout error = %v, want ErrInvalidConfig", err)
	}
}

func TestModelValidateRejectsNaNAndInfPrices(t *testing.T) {
	svc := &ModelService{}
	base := Model{
		ID: uuid.New(), ProviderID: uuid.New(), RemoteModelName: "gpt-test",
		Kind: ModelKindChat, ContextWindowTokens: MinGenerationContextTokens,
		MaxOutputTokens: 4096, Status: ModelDisabled,
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		m1 := base
		m1.InputPricePerMillion = bad
		if err := svc.validate(context.Background(), &m1); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("input price %v error = %v, want ErrInvalidConfig", bad, err)
		}
		m2 := base
		m2.OutputPricePerMillion = bad
		if err := svc.validate(context.Background(), &m2); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("output price %v error = %v, want ErrInvalidConfig", bad, err)
		}
	}
}

type pass6MCPRepo struct {
	MCPRepository
	current MCP
	updated MCP
	cred    *ProviderCredential
}

func (r *pass6MCPRepo) GetMCP(context.Context, uuid.UUID) (MCP, error) { return r.current, nil }

func (r *pass6MCPRepo) UpdateMCP(_ context.Context, _ uuid.UUID, mcp MCP, cred *ProviderCredential, _ OutboxEvent) (MCP, error) {
	r.updated = mcp
	r.cred = cred
	return mcp, nil
}

func TestMCPUpdateClearsKeyVersionOnNoneAndRequiresCredentialsOnEnable(t *testing.T) {
	mcpID := uuid.New()
	admin := Principal{UserID: uuid.New(), Role: RoleAdmin}

	// 1. bearer -> none must clear KeyVersion.
	repo := &pass6MCPRepo{
		current: MCP{ID: mcpID, Name: "m1", Endpoint: "https://example.com/mcp", AuthType: "bearer", KeyVersion: "v1", RiskLevel: "low", Status: "enabled", UpdatedAt: time.Now().UTC()},
	}
	svc := &MCPService{repo: repo}
	updated, err := svc.Update(context.Background(), admin, mcpID, MCPInput{
		Name: "m1", Endpoint: "https://example.com/mcp", AuthType: "none", RiskLevel: "low", Status: "enabled",
	})
	if err != nil {
		t.Fatalf("Update bearer->none error = %v", err)
	}
	if updated.KeyVersion != "" || repo.updated.KeyVersion != "" {
		t.Fatalf("expected cleared KeyVersion on auth_type=none, got %q", updated.KeyVersion)
	}

	// 2. none -> bearer with empty credentials must fail with ErrInvalidConfig.
	repo.current = MCP{ID: mcpID, Name: "m1", Endpoint: "https://example.com/mcp", AuthType: "none", KeyVersion: "", RiskLevel: "low", Status: "enabled"}
	if _, err := svc.Update(context.Background(), admin, mcpID, MCPInput{
		Name: "m1", Endpoint: "https://example.com/mcp", AuthType: "bearer", Credentials: "", RiskLevel: "low", Status: "enabled",
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Update none->bearer without credentials error = %v, want ErrInvalidConfig", err)
	}
}
