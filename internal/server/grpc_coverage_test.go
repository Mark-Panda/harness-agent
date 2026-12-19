package server

import (
	"context"
	"testing"
	"time"

	harnessv1 "github.com/Mark-Panda/harness-agent/api/harness/v1"
	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/platform/config"
	"github.com/Mark-Panda/harness-agent/internal/service"
	"github.com/Mark-Panda/harness-agent/internal/service/mocks"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeFullUserSkillStore 实现 UserSkillRepository，供 gRPC 与 HTTP 技能 CRUD 适配层测试复用。
type fakeFullUserSkillStore struct {
	skill     biz.UserSkill
	skills    []biz.UserSkill
	revisions []biz.UserSkillRevision
	revision  biz.UserSkillRevision
	files     []biz.SkillBundleFile
	file      biz.SkillBundleFile
	settings  biz.UserSkillSynthesisSettings
	runs      []biz.SkillSynthesisRun
	err       error
}

func (f *fakeFullUserSkillStore) CreateUserSkill(_ context.Context, skill biz.UserSkill, _ biz.OutboxEvent) (biz.UserSkill, error) {
	if f.err != nil {
		return biz.UserSkill{}, f.err
	}
	if skill.ID == uuid.Nil {
		skill.ID = uuid.New()
	}
	f.skill = skill
	return skill, nil
}
func (f *fakeFullUserSkillStore) UpdateUserSkill(_ context.Context, skill biz.UserSkill, _ biz.OutboxEvent) (biz.UserSkill, error) {
	if f.err != nil {
		return biz.UserSkill{}, f.err
	}
	f.skill = skill
	return skill, nil
}
func (f *fakeFullUserSkillStore) GetUserSkill(_ context.Context, _, _ uuid.UUID) (biz.UserSkill, error) {
	if f.err != nil {
		return biz.UserSkill{}, f.err
	}
	return f.skill, nil
}
func (f *fakeFullUserSkillStore) ListUserSkills(_ context.Context, _ uuid.UUID, _ int) ([]biz.UserSkill, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.skills, nil
}
func (f *fakeFullUserSkillStore) ListUserSkillsByIDs(_ context.Context, _ uuid.UUID, _ []uuid.UUID) ([]biz.UserSkill, error) {
	return f.skills, f.err
}
func (f *fakeFullUserSkillStore) ListUserSkillRevisions(_ context.Context, _, _ uuid.UUID, _ int) ([]biz.UserSkillRevision, error) {
	return f.revisions, f.err
}
func (f *fakeFullUserSkillStore) GetUserSkillRevision(_ context.Context, _, _, _ uuid.UUID) (biz.UserSkillRevision, error) {
	return f.revision, f.err
}
func (f *fakeFullUserSkillStore) PublishUserSkill(_ context.Context, _, _ uuid.UUID, _ biz.OutboxEvent) (biz.UserSkill, error) {
	if f.err != nil {
		return biz.UserSkill{}, f.err
	}
	out := f.skill
	out.Status = biz.UserSkillPublished
	return out, nil
}
func (f *fakeFullUserSkillStore) DisableUserSkill(_ context.Context, _, _ uuid.UUID, _ biz.OutboxEvent) (biz.UserSkill, error) {
	if f.err != nil {
		return biz.UserSkill{}, f.err
	}
	out := f.skill
	out.Status = biz.UserSkillDisabled
	return out, nil
}
func (f *fakeFullUserSkillStore) DeleteUserSkill(_ context.Context, _, _ uuid.UUID, _ biz.OutboxEvent) error {
	return f.err
}
func (f *fakeFullUserSkillStore) ReplaceUserSkillBundle(_ context.Context, _, _ uuid.UUID, _ biz.SkillBundleInfo, _ []biz.SkillBundleFile, _ biz.OutboxEvent) error {
	return f.err
}
func (f *fakeFullUserSkillStore) ListUserSkillFileMeta(_ context.Context, _, _ uuid.UUID) ([]biz.SkillBundleFile, error) {
	return f.files, f.err
}
func (f *fakeFullUserSkillStore) GetUserSkillFile(_ context.Context, _, _ uuid.UUID, _ string) (biz.SkillBundleFile, error) {
	return f.file, f.err
}
func (f *fakeFullUserSkillStore) SetUserSkillBundleExecution(_ context.Context, _, _ uuid.UUID, enabled bool, _ biz.OutboxEvent) error {
	if f.err != nil {
		return f.err
	}
	f.skill.Bundle.ExecutionEnabled = enabled
	return nil
}
func (f *fakeFullUserSkillStore) GetUserSkillSynthesisSettings(_ context.Context, userID uuid.UUID) (biz.UserSkillSynthesisSettings, error) {
	if f.err != nil {
		return biz.UserSkillSynthesisSettings{}, f.err
	}
	out := f.settings
	out.UserID = userID
	return out, nil
}
func (f *fakeFullUserSkillStore) UpsertUserSkillSynthesisSettings(_ context.Context, settings biz.UserSkillSynthesisSettings, _ biz.OutboxEvent) (biz.UserSkillSynthesisSettings, error) {
	if f.err != nil {
		return biz.UserSkillSynthesisSettings{}, f.err
	}
	f.settings = settings
	return settings, nil
}
func (f *fakeFullUserSkillStore) StartSkillSynthesisRun(_ context.Context, run biz.SkillSynthesisRun) (biz.SkillSynthesisRun, error) {
	return run, f.err
}
func (f *fakeFullUserSkillStore) FinishSkillSynthesisRun(_ context.Context, _, _ uuid.UUID, _ biz.SkillSynthesisRunUpdate) (biz.SkillSynthesisRun, error) {
	return biz.SkillSynthesisRun{}, f.err
}
func (f *fakeFullUserSkillStore) ListSkillSynthesisRuns(_ context.Context, _ uuid.UUID, _ int) ([]biz.SkillSynthesisRun, error) {
	return f.runs, f.err
}
func (f *fakeFullUserSkillStore) GetSkillSynthesisWatermark(_ context.Context, _ uuid.UUID) (time.Time, bool, error) {
	return time.Time{}, false, f.err
}
func (f *fakeFullUserSkillStore) AdvanceSkillSynthesisWatermark(_ context.Context, _ uuid.UUID, _ time.Time) error {
	return f.err
}
func (f *fakeFullUserSkillStore) CountAutoUserSkillsSince(_ context.Context, _ uuid.UUID, _ time.Time) (int, error) {
	return 0, f.err
}
func (f *fakeFullUserSkillStore) EnqueueSkillSynthesis(_ context.Context, _ biz.SkillSynthesisTask, _ time.Time) error {
	return f.err
}
func (f *fakeFullUserSkillStore) ListEnabledUserIDs(_ context.Context, userIDs []uuid.UUID) ([]uuid.UUID, error) {
	return userIDs, f.err
}

// TestNewGRPCServerStartStopAndMetadataCarrier 覆盖 NewGRPCServer 选项、启动停机与 OTel metadata carrier。
func TestNewGRPCServerStartStopAndMetadataCarrier(t *testing.T) {
	ctrl := gomock.NewController(t)
	providers, _ := biz.NewProviderService(mocks.NewMockProviderRepository(ctrl), mocks.NewMockCredentialCipher(ctrl))
	models, _ := biz.NewModelService(mocks.NewMockModelRepository(ctrl))
	policies, _ := biz.NewPolicyService(mocks.NewMockPolicyRepository(ctrl))
	agents, _ := biz.NewAgentService(mocks.NewMockAgentRepository(ctrl), biz.QuotaLimits{})
	sessions, _ := biz.NewSessionService(mocks.NewMockSessionRepository(ctrl), biz.QuotaLimits{})
	platform, _ := service.NewPlatformService(providers, models, policies, &biz.SkillService{}, &biz.MCPService{}, agents, sessions, &biz.RunService{}, &biz.IdempotencyService{})

	if _, err := NewGRPCServer("", &grpcContractAuth{}, platform); err == nil {
		t.Fatal("expected error for empty addr")
	}
	if _, err := NewGRPCServer("127.0.0.1:0", &grpcContractAuth{}, platform, WithGRPCTLS(config.HTTPTLSConfig{Enabled: true, CertFile: "/no/cert", KeyFile: "/no/key"})); err == nil {
		t.Fatal("expected TLS load error")
	}

	// 验证 metadata carrier Get/Set/Keys。
	carrier := grpcMetadataCarrier(metadata.New(nil))
	if got := carrier.Get("traceparent"); got != "" {
		t.Fatalf("empty Get = %q", got)
	}
	carrier.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if got := carrier.Get("traceparent"); got == "" {
		t.Fatal("expected stored traceparent")
	}
	if len(carrier.Keys()) != 1 {
		t.Fatalf("Keys = %v", carrier.Keys())
	}

	adminPrincipal := biz.Principal{UserID: uuid.New(), Role: biz.RoleAdmin}
	srv, err := NewGRPCServer("127.0.0.1:0", &grpcContractAuth{principal: adminPrincipal}, platform,
		WithGRPCRateLimits(APILimiters{}),
	)
	if err != nil {
		t.Fatalf("NewGRPCServer() = %v", err)
	}
	startErr := make(chan error, 1)
	go func() { startErr <- srv.Start(context.Background()) }()
	deadline := time.Now().Add(2 * time.Second)
	var listenAddr string
	for time.Now().Before(deadline) {
		if listenAddr = srv.listenAddr(); listenAddr != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if listenAddr == "" {
		t.Fatal("gRPC server did not start listening")
	}
	conn, err := grpc.NewClient(listenAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := harnessv1.NewProviderServiceClient(conn)
	if _, err := client.ListProviders(context.Background(), &harnessv1.ListProvidersRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected unauthenticated on live gRPC server, got %v", err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := <-startErr; err != nil {
		t.Fatalf("Start() returned %v", err)
	}
}

// TestPlatformGRPCServerFullCRUD 覆盖 Provider/Model/Policy/Agent/Session/Message/UserSkill 全部 gRPC RPC。
func TestPlatformGRPCServerFullCRUD(t *testing.T) {
	ctrl := gomock.NewController(t)
	providerRepo := mocks.NewMockProviderRepository(ctrl)
	cipher := mocks.NewMockCredentialCipher(ctrl)
	modelRepo := mocks.NewMockModelRepository(ctrl)
	policyRepo := mocks.NewMockPolicyRepository(ctrl)
	agentRepo := mocks.NewMockAgentRepository(ctrl)
	sessionRepo := mocks.NewMockSessionRepository(ctrl)
	userSkillStore := &fakeFullUserSkillStore{}

	providers, _ := biz.NewProviderService(providerRepo, cipher)
	models, _ := biz.NewModelService(modelRepo)
	policies, _ := biz.NewPolicyService(policyRepo)
	agents, _ := biz.NewAgentService(agentRepo, biz.QuotaLimits{})
	sessions, _ := biz.NewSessionService(sessionRepo, biz.QuotaLimits{})
	userSkills, _ := biz.NewUserSkillService(userSkillStore)
	platform, _ := service.NewPlatformService(providers, models, policies, &biz.SkillService{}, &biz.MCPService{}, agents, sessions, &biz.RunService{}, &biz.IdempotencyService{})
	platform.UserSkills = userSkills

	srv := &platformGRPCServer{platform: platform}
	adminID := uuid.New()
	adminCtx := biz.WithPrincipal(context.Background(), biz.Principal{UserID: adminID, Role: biz.RoleAdmin})
	unauthCtx := context.Background()

	// 1. Provider RPCs
	providerID := uuid.New()
	cipher.EXPECT().Seal([]byte("sk-live-secret")).Return([]byte("enc"), "v1", nil)
	providerRepo.EXPECT().CreateProvider(gomock.Any(), adminID, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, p biz.Provider, _ biz.ProviderCredential, _ biz.OutboxEvent) (biz.Provider, error) {
			p.ID = providerID
			return p, nil
		})
	if resp, err := srv.CreateProvider(adminCtx, &harnessv1.CreateProviderRequest{Name: "openai", BaseUrl: "https://api.example.com", ApiKey: "sk-live-secret", Status: "enabled"}); err != nil || resp.GetProvider().GetId() != providerID.String() {
		t.Fatalf("CreateProvider = (%v, %v)", resp, err)
	}
	if _, err := srv.CreateProvider(unauthCtx, &harnessv1.CreateProviderRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("CreateProvider unauth = %v", err)
	}
	providerRepo.EXPECT().UpdateProvider(gomock.Any(), adminID, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, p biz.Provider, _ *biz.ProviderCredential, _ biz.OutboxEvent) (biz.Provider, error) {
			return p, nil
		})
	if resp, err := srv.UpdateProvider(adminCtx, &harnessv1.UpdateProviderRequest{Id: providerID.String(), Name: "openai-2", BaseUrl: "https://api.example.com", Status: "enabled"}); err != nil || resp.GetProvider().GetName() != "openai-2" {
		t.Fatalf("UpdateProvider = (%v, %v)", resp, err)
	}
	if _, err := srv.UpdateProvider(adminCtx, &harnessv1.UpdateProviderRequest{Id: "bad-uuid"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("UpdateProvider bad uuid = %v", err)
	}
	providerRepo.EXPECT().GetProvider(gomock.Any(), providerID).Return(biz.Provider{ID: providerID, Name: "openai-2", BaseURL: "https://api.example.com", Status: biz.ProviderEnabled}, nil)
	if resp, err := srv.GetProvider(adminCtx, &harnessv1.GetProviderRequest{Id: providerID.String()}); err != nil || resp.GetProvider().GetName() != "openai-2" {
		t.Fatalf("GetProvider = (%v, %v)", resp, err)
	}
	providerRepo.EXPECT().ListProviders(gomock.Any()).Return([]biz.Provider{{ID: providerID, Name: "openai-2"}}, nil)
	if resp, err := srv.ListProviders(adminCtx, &harnessv1.ListProvidersRequest{}); err != nil || len(resp.GetItems()) != 1 {
		t.Fatalf("ListProviders = (%v, %v)", resp, err)
	}
	providerRepo.EXPECT().DeleteProvider(gomock.Any(), adminID, providerID, gomock.Any()).Return(nil)
	if _, err := srv.DeleteProvider(adminCtx, &harnessv1.DeleteProviderRequest{Id: providerID.String()}); err != nil {
		t.Fatalf("DeleteProvider = %v", err)
	}

	// 2. Model RPCs
	modelID := uuid.New()
	verifiedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	modelRepo.EXPECT().GetProvider(gomock.Any(), providerID).Return(biz.Provider{ID: providerID, Status: biz.ProviderEnabled}, nil).Times(2)
	modelRepo.EXPECT().CreateModel(gomock.Any(), adminID, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, m biz.Model, _ biz.OutboxEvent) (biz.Model, error) { m.ID = modelID; return m, nil })
	if resp, err := srv.CreateModel(adminCtx, &harnessv1.CreateModelRequest{
		ProviderId: providerID.String(), RemoteModelName: "gpt-4o", Kind: "chat",
		ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Status: "enabled",
		VerificationSource: "admin", VerifiedAt: timestamppb.New(verifiedAt),
	}); err != nil || resp.GetModel().GetId() != modelID.String() {
		t.Fatalf("CreateModel = (%v, %v)", resp, err)
	}
	modelRepo.EXPECT().UpdateModel(gomock.Any(), adminID, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, m biz.Model, _ biz.OutboxEvent) (biz.Model, error) { return m, nil })
	if resp, err := srv.UpdateModel(adminCtx, &harnessv1.UpdateModelRequest{
		Id: modelID.String(), ProviderId: providerID.String(), RemoteModelName: "gpt-4o-mini", Kind: "chat",
		ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Status: "enabled",
		VerificationSource: "admin", VerifiedAt: timestamppb.New(verifiedAt),
	}); err != nil || resp.GetModel().GetRemoteModelName() != "gpt-4o-mini" {
		t.Fatalf("UpdateModel = (%v, %v)", resp, err)
	}
	modelRepo.EXPECT().GetModel(gomock.Any(), modelID).Return(biz.Model{ID: modelID, ProviderID: providerID, RemoteModelName: "gpt-4o-mini", Kind: biz.ModelKindChat, Status: biz.ModelEnabled}, nil)
	if resp, err := srv.GetModel(adminCtx, &harnessv1.GetModelRequest{Id: modelID.String()}); err != nil || resp.GetModel().GetId() != modelID.String() {
		t.Fatalf("GetModel = (%v, %v)", resp, err)
	}
	pidStr := providerID.String()
	modelRepo.EXPECT().ListModels(gomock.Any(), &providerID).Return([]biz.Model{{ID: modelID, ProviderID: providerID, RemoteModelName: "gpt-4o-mini"}}, nil)
	if resp, err := srv.ListModels(adminCtx, &harnessv1.ListModelsRequest{ProviderId: &pidStr}); err != nil || len(resp.GetItems()) != 1 {
		t.Fatalf("ListModels = (%v, %v)", resp, err)
	}
	modelRepo.EXPECT().DeleteModel(gomock.Any(), adminID, modelID, gomock.Any()).Return(nil)
	if _, err := srv.DeleteModel(adminCtx, &harnessv1.DeleteModelRequest{Id: modelID.String()}); err != nil {
		t.Fatalf("DeleteModel = %v", err)
	}

	// 3. Policy RPCs
	policyID := uuid.New()
	policySample := biz.ModelPolicy{ID: policyID, Name: "default", Version: 1, Status: biz.PolicyDraft, MinContextTokens: 1_000_000, Candidates: []biz.PolicyCandidate{{ModelID: modelID, Priority: 1}}}
	policyRepo.EXPECT().CreatePolicy(gomock.Any(), adminID, gomock.Any(), gomock.Any()).Return(policySample, nil)
	if resp, err := srv.CreatePolicy(adminCtx, &harnessv1.CreatePolicyRequest{
		Name: "default", MinContextTokens: 1_000_000,
		Candidates: []*harnessv1.PolicyCandidate{{ModelId: modelID.String(), Priority: 1}},
	}); err != nil || resp.GetPolicy().GetId() != policyID.String() {
		t.Fatalf("CreatePolicy = (%v, %v)", resp, err)
	}
	policyRepo.EXPECT().GetPolicy(gomock.Any(), policyID).Return(policySample, nil)
	policyRepo.EXPECT().UpdatePolicy(gomock.Any(), adminID, gomock.Any(), gomock.Any()).Return(policySample, nil)
	if _, err := srv.UpdatePolicy(adminCtx, &harnessv1.UpdatePolicyRequest{
		Id: policyID.String(), MinContextTokens: 1_000_000,
		Candidates: []*harnessv1.PolicyCandidate{{ModelId: modelID.String(), Priority: 1}},
	}); err != nil {
		t.Fatalf("UpdatePolicy = %v", err)
	}
	policyRepo.EXPECT().GetPolicy(gomock.Any(), policyID).Return(policySample, nil)
	if _, err := srv.GetPolicy(adminCtx, &harnessv1.GetPolicyRequest{Id: policyID.String()}); err != nil {
		t.Fatalf("GetPolicy = %v", err)
	}
	policyRepo.EXPECT().GetPolicy(gomock.Any(), policyID).Return(policySample, nil)
	policyRepo.EXPECT().ListModelsByIDs(gomock.Any(), []uuid.UUID{modelID}).Return([]biz.Model{{
		ID: modelID, ProviderID: providerID, Kind: biz.ModelKindChat, Status: biz.ModelEnabled,
		ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, VerificationSource: "admin", VerifiedAt: &verifiedAt,
	}}, nil)
	policyRepo.EXPECT().UpdatePolicy(gomock.Any(), adminID, gomock.Any(), gomock.Any()).Return(biz.ModelPolicy{ID: policyID, Name: "default", Version: 1, Status: biz.PolicyPublished}, nil)
	if resp, err := srv.PublishPolicy(adminCtx, &harnessv1.PublishPolicyRequest{Id: policyID.String()}); err != nil || resp.GetPolicy().GetStatus() != "published" {
		t.Fatalf("PublishPolicy = (%v, %v)", resp, err)
	}
	policyRepo.EXPECT().GetPolicy(gomock.Any(), policyID).Return(biz.ModelPolicy{ID: policyID, Name: "default", Version: 1, Status: biz.PolicyPublished, MinContextTokens: 1_000_000}, nil)
	policyRepo.EXPECT().NextPolicyVersion(gomock.Any(), "default").Return(2, nil)
	policyRepo.EXPECT().CreatePolicy(gomock.Any(), adminID, gomock.Any(), gomock.Any()).Return(biz.ModelPolicy{ID: uuid.New(), Name: "default", Version: 2, Status: biz.PolicyDraft}, nil)
	if resp, err := srv.CreatePolicyVersion(adminCtx, &harnessv1.CreatePolicyVersionRequest{Id: policyID.String()}); err != nil || resp.GetPolicy().GetVersion() != 2 {
		t.Fatalf("CreatePolicyVersion = (%v, %v)", resp, err)
	}
	policyRepo.EXPECT().ListPolicies(gomock.Any()).Return([]biz.ModelPolicy{policySample}, nil)
	if resp, err := srv.ListPolicies(adminCtx, &harnessv1.ListPoliciesRequest{}); err != nil || len(resp.GetItems()) != 1 {
		t.Fatalf("ListPolicies = (%v, %v)", resp, err)
	}
	policyRepo.EXPECT().DeletePolicy(gomock.Any(), adminID, policyID, gomock.Any()).Return(nil)
	if _, err := srv.DeletePolicy(adminCtx, &harnessv1.DeletePolicyRequest{Id: policyID.String()}); err != nil {
		t.Fatalf("DeletePolicy = %v", err)
	}

	// 4. Agent RPCs
	agentID := uuid.New()
	policyIDStr := policyID.String()
	policyVer := int32(1)
	agentSample := biz.Agent{ID: agentID, UserID: adminID, Name: "bot", Mode: biz.AgentModeReact, Version: 1, Status: biz.AgentDraft, ModelPolicyID: &policyID, ModelPolicyVersion: intPtr(1)}
	agentRepo.EXPECT().CountAgents(gomock.Any(), adminID).Return(int64(0), nil)
	agentRepo.EXPECT().GetPolicy(gomock.Any(), policyID).Return(biz.ModelPolicy{ID: policyID, Name: "default", Version: 1, Status: biz.PolicyPublished, MinContextTokens: 1_000_000}, nil)
	agentRepo.EXPECT().CreateAgent(gomock.Any(), gomock.Any(), gomock.Any()).Return(agentSample, nil)
	if resp, err := srv.CreateAgent(adminCtx, &harnessv1.CreateAgentRequest{
		Name: "bot", Mode: "react", ModelPolicyId: &policyIDStr, ModelPolicyVersion: &policyVer,
	}); err != nil || resp.GetAgent().GetId() != agentID.String() {
		t.Fatalf("CreateAgent = (%v, %v)", resp, err)
	}
	agentRepo.EXPECT().GetAgent(gomock.Any(), adminID, agentID).Return(agentSample, nil)
	agentRepo.EXPECT().GetPolicy(gomock.Any(), policyID).Return(biz.ModelPolicy{ID: policyID, Name: "default", Version: 1, Status: biz.PolicyPublished, MinContextTokens: 1_000_000}, nil).Times(2)
	agentRepo.EXPECT().ListPublishedAgentIDsByName(gomock.Any(), adminID, "bot").Return(nil, nil)
	agentRepo.EXPECT().ListModelsByIDs(gomock.Any(), gomock.Any()).Return([]biz.Model{}, nil)
	agentRepo.EXPECT().ListSkillsByIDs(gomock.Any(), gomock.Any()).Return([]biz.Skill{}, nil)
	agentRepo.EXPECT().ListMCPsByIDs(gomock.Any(), gomock.Any()).Return([]biz.MCP{}, nil)
	agentRepo.EXPECT().UpdateAgent(gomock.Any(), gomock.Any(), gomock.Any()).Return(biz.Agent{ID: agentID, UserID: adminID, Name: "bot", Mode: biz.AgentModeReact, Status: biz.AgentPublished}, nil)
	if resp, err := srv.PublishAgent(adminCtx, &harnessv1.PublishAgentRequest{Id: agentID.String()}); err != nil || resp.GetAgent().GetStatus() != "published" {
		t.Fatalf("PublishAgent = (%v, %v)", resp, err)
	}
	agentRepo.EXPECT().GetAgent(gomock.Any(), adminID, agentID).Return(agentSample, nil)
	agentRepo.EXPECT().CountAgents(gomock.Any(), adminID).Return(int64(1), nil)
	agentRepo.EXPECT().NextAgentVersion(gomock.Any(), adminID, "bot").Return(2, nil)
	agentRepo.EXPECT().CreateAgentVersion(gomock.Any(), gomock.Any(), agentID, gomock.Any()).Return(biz.Agent{ID: uuid.New(), UserID: adminID, Name: "bot", Version: 2, Mode: biz.AgentModeReact, Status: biz.AgentDraft}, nil)
	if resp, err := srv.CreateAgentVersion(adminCtx, &harnessv1.CreateAgentVersionRequest{Id: agentID.String()}); err != nil || resp.GetAgent().GetVersion() != 2 {
		t.Fatalf("CreateAgentVersion = (%v, %v)", resp, err)
	}
	agentRepo.EXPECT().GetAgent(gomock.Any(), adminID, agentID).Return(agentSample, nil)
	agentRepo.EXPECT().DeleteAgent(gomock.Any(), adminID, agentID, gomock.Any()).Return(nil)
	if _, err := srv.DeleteAgent(adminCtx, &harnessv1.DeleteAgentRequest{Id: agentID.String()}); err != nil {
		t.Fatalf("DeleteAgent = %v", err)
	}

	// 5. Session & Message RPCs
	sessionID := uuid.New()
	sessionSample := biz.Session{ID: sessionID, UserID: adminID, Title: "chat", Status: biz.SessionActive, Version: 1}
	sessionRepo.EXPECT().GetSession(gomock.Any(), adminID, sessionID).Return(sessionSample, nil)
	if resp, err := srv.GetSession(adminCtx, &harnessv1.GetSessionRequest{Id: sessionID.String()}); err != nil || resp.GetSession().GetId() != sessionID.String() {
		t.Fatalf("GetSession = (%v, %v)", resp, err)
	}
	sessionRepo.EXPECT().GetSession(gomock.Any(), adminID, sessionID).Return(sessionSample, nil)
	sessionRepo.EXPECT().ArchiveSession(gomock.Any(), gomock.Any(), gomock.Any()).Return(biz.Session{ID: sessionID, UserID: adminID, Status: biz.SessionArchived, Version: 2}, nil)
	if resp, err := srv.ArchiveSession(adminCtx, &harnessv1.ArchiveSessionRequest{Id: sessionID.String()}); err != nil || resp.GetSession().GetStatus() != "archived" {
		t.Fatalf("ArchiveSession = (%v, %v)", resp, err)
	}
	sessionRepo.EXPECT().GetSession(gomock.Any(), adminID, sessionID).Return(sessionSample, nil)
	sessionRepo.EXPECT().AppendMessage(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, m biz.Message, _ biz.OutboxEvent) (biz.Message, error) { m.ID = uuid.New(); return m, nil })
	if resp, err := srv.AppendMessage(adminCtx, &harnessv1.AppendMessageRequest{SessionId: sessionID.String(), Content: "hello"}); err != nil || resp.GetMessage().GetContent() != "hello" {
		t.Fatalf("AppendMessage = (%v, %v)", resp, err)
	}

	// 6. UserSkill RPCs
	params, _ := structpb.NewStruct(map[string]any{"type": "object"})
	createdSkill, err := srv.CreateUserSkill(adminCtx, &harnessv1.CreateUserSkillRequest{
		Name: "daily-brief", Description: "brief", PromptTemplate: "summarize", Parameters: params,
	})
	if err != nil || createdSkill.GetSkill().GetName() != "daily-brief" {
		t.Fatalf("CreateUserSkill = (%v, %v)", createdSkill, err)
	}
	skillID := createdSkill.GetSkill().GetId()
	userSkillStore.skill.Origin = biz.UserSkillOriginAuto
	userSkillStore.skill.Status = biz.UserSkillAutoGenerated
	if resp, err := srv.UpdateUserSkill(adminCtx, &harnessv1.UpdateUserSkillRequest{
		Id: skillID, Description: "brief-2", PromptTemplate: "summarize-2", Parameters: params,
	}); err != nil || resp.GetSkill().GetDescription() != "brief-2" {
		t.Fatalf("UpdateUserSkill = (%v, %v)", resp, err)
	}
	if resp, err := srv.GetUserSkill(adminCtx, &harnessv1.GetUserSkillRequest{Id: skillID}); err != nil || resp.GetSkill().GetId() != skillID {
		t.Fatalf("GetUserSkill = (%v, %v)", resp, err)
	}
	if resp, err := srv.PublishUserSkill(adminCtx, &harnessv1.PublishUserSkillRequest{Id: skillID}); err != nil || resp.GetSkill().GetStatus() != "published" {
		t.Fatalf("PublishUserSkill = (%v, %v)", resp, err)
	}
	if resp, err := srv.DisableUserSkill(adminCtx, &harnessv1.DisableUserSkillRequest{Id: skillID}); err != nil || resp.GetSkill().GetStatus() != "disabled" {
		t.Fatalf("DisableUserSkill = (%v, %v)", resp, err)
	}
	if _, err := srv.DeleteUserSkill(adminCtx, &harnessv1.DeleteUserSkillRequest{Id: skillID}); err != nil {
		t.Fatalf("DeleteUserSkill = %v", err)
	}
}

func intPtr(v int) *int { return &v }
