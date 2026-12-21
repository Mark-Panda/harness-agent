package biz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeScopedVectorIndexes struct {
	indexes     []EmbeddingIndex
	globalCount int64
	userCounts  map[uuid.UUID]int64
	retired     []string
}

func (f *fakeScopedVectorIndexes) ListIndexes(context.Context) ([]EmbeddingIndex, error) {
	return append([]EmbeddingIndex(nil), f.indexes...), nil
}
func (f *fakeScopedVectorIndexes) GetIndex(_ context.Context, version string) (EmbeddingIndex, error) {
	for _, idx := range f.indexes {
		if idx.Version == version {
			return idx, nil
		}
	}
	return EmbeddingIndex{}, ErrResourceNotFound
}
func (f *fakeScopedVectorIndexes) CreateIndex(_ context.Context, index EmbeddingIndex) (EmbeddingIndex, error) {
	f.indexes = append(f.indexes, index)
	return index, nil
}
func (f *fakeScopedVectorIndexes) ActivateIndex(_ context.Context, version string) (EmbeddingIndex, error) {
	for i := range f.indexes {
		if f.indexes[i].Status == EmbeddingIndexActive {
			f.indexes[i].Status = EmbeddingIndexRetired
		}
		if f.indexes[i].Version == version {
			f.indexes[i].Status = EmbeddingIndexActive
			return f.indexes[i], nil
		}
	}
	return EmbeddingIndex{}, ErrResourceNotFound
}
func (f *fakeScopedVectorIndexes) RetireIndex(_ context.Context, version string) error {
	f.retired = append(f.retired, version)
	for i := range f.indexes {
		if f.indexes[i].Version == version && f.indexes[i].Status == EmbeddingIndexStaging {
			f.indexes[i].Status = EmbeddingIndexRetired
		}
	}
	return nil
}
func (f *fakeScopedVectorIndexes) SetDualWrite(context.Context, string, bool) error { return nil }
func (f *fakeScopedVectorIndexes) CountVectors(context.Context, string) (int64, error) {
	return f.globalCount, nil
}
func (f *fakeScopedVectorIndexes) CountUserVectors(_ context.Context, userID uuid.UUID, _ string) (int64, error) {
	return f.userCounts[userID], nil
}
func (f *fakeScopedVectorIndexes) CountIndexedMessages(context.Context, string) (int64, error) {
	return 0, nil
}
func (f *fakeScopedVectorIndexes) CountEligibleMessages(context.Context) (int64, error) {
	return 10, nil
}
func (f *fakeScopedVectorIndexes) ListUnembeddedMessages(context.Context, string, int) ([]Message, error) {
	return nil, nil
}

type fakeAuditEmbeddingModel struct {
	providerID uuid.UUID
	model      string
	dim        int
}

func (f *fakeAuditEmbeddingModel) GetEnabledEmbeddingModel(context.Context) (uuid.UUID, string, int, error) {
	return f.providerID, f.model, f.dim, nil
}

type fakeAuditProviderReader struct{}

func (fakeAuditProviderReader) GetProvider(_ context.Context, id uuid.UUID) (Provider, error) {
	return Provider{ID: id, Name: "p"}, nil
}

type noopAuditMemoryQueue struct{}

func (noopAuditMemoryQueue) EnqueueMemory(context.Context, MemoryTask, time.Time) error { return nil }

func TestVectorStatusForPrincipalIsolatesNonAdminCount(t *testing.T) {
	pID := uuid.New()
	u1, u2 := uuid.New(), uuid.New()
	indexes := &fakeScopedVectorIndexes{
		indexes: []EmbeddingIndex{{
			ProviderID: pID, Model: "emb-1", Dimension: EmbeddingDimension,
			Version: "v1", Status: EmbeddingIndexActive,
		}},
		globalCount: 500,
		userCounts:  map[uuid.UUID]int64{u1: 7, u2: 19},
	}
	svc, err := NewVectorStatusService(&fakeAuditEmbeddingModel{providerID: pID, model: "emb-1", dim: EmbeddingDimension}, indexes, fakeAuditProviderReader{}, true)
	if err != nil {
		t.Fatal(err)
	}
	adminStatus, err := svc.StatusForPrincipal(context.Background(), Principal{UserID: u1, Role: RoleAdmin})
	if err != nil || adminStatus.VectorCount != 500 {
		t.Fatalf("admin status = %+v, %v", adminStatus, err)
	}
	userStatus, err := svc.StatusForPrincipal(context.Background(), Principal{UserID: u1, Role: RoleUser})
	if err != nil || userStatus.VectorCount != 7 {
		t.Fatalf("regular user should only see own vector count (7), got %+v, %v", userStatus, err)
	}
}

func TestMemoryIndexMaintainRetiresStuckStagingOnSecondModelSwitch(t *testing.T) {
	pID := uuid.New()
	indexes := &fakeScopedVectorIndexes{
		indexes: []EmbeddingIndex{
			{ProviderID: pID, Model: "model-a", Dimension: EmbeddingDimension, Version: "v-a", Status: EmbeddingIndexActive},
			{ProviderID: pID, Model: "model-b-broken", Dimension: EmbeddingDimension, Version: "v-b", Status: EmbeddingIndexStaging},
		},
	}
	models := &fakeAuditEmbeddingModel{providerID: pID, model: "model-c", dim: EmbeddingDimension}
	svc, err := NewMemoryIndexService(indexes, models, noopAuditMemoryQueue{}, MemoryIndexServiceConfig{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Maintain(context.Background())
	if err != nil {
		t.Fatalf("Maintain() = %v", err)
	}
	if len(indexes.retired) != 1 || indexes.retired[0] != "v-b" {
		t.Fatalf("expected stuck staging v-b to be retired, got %v", indexes.retired)
	}
	if res.Staging == nil || res.Staging.Model != "model-c" {
		t.Fatalf("expected new staging for model-c, got %+v", res.Staging)
	}
}

func TestNormalizeRerankScoresHandlesNegativeLogits(t *testing.T) {
	got := normalizeRerankScores([]float64{-2.0, -0.5, 1.5})
	for i, s := range got {
		if s <= 0 || s >= 1 {
			t.Fatalf("normalized[%d] = %v, want strictly in (0,1)", i, s)
		}
	}
	if !(got[0] < got[1] && got[1] < got[2]) {
		t.Fatalf("order was not preserved: %v", got)
	}
}

func TestLexicalRelevanceBoundsLargeInputCPU(t *testing.T) {
	hugeQuery := strings.Repeat("中文查询内容性能压测", 100_000)
	started := time.Now()
	score := lexicalRelevance("中文查询偏好", hugeQuery)
	elapsed := time.Since(started)
	if score <= 0 {
		t.Fatalf("score = %v, want > 0", score)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("lexicalRelevance on huge query took too long: %v", elapsed)
	}
}

func TestBuildFeishuApprovalCardIncludesRedactedArguments(t *testing.T) {
	card := buildFeishuApprovalCard("等待审批", uuid.New(), []ToolApproval{{
		ID:        uuid.New(),
		ToolName:  "http_request",
		RiskLevel: "high",
		Status:    ApprovalPending,
		Arguments: json.RawMessage(`{"url":"https://api.example.com/deploy","headers":{"Authorization":"Bearer top-secret-xyz"}}`),
	}}, 4096)
	raw, _ := json.Marshal(card)
	text := string(raw)
	if !strings.Contains(text, "api.example.com/deploy") {
		t.Fatalf("approval card missing tool arguments preview: %s", text)
	}
	if strings.Contains(text, "top-secret-xyz") {
		t.Fatalf("approval card leaked secret argument: %s", text)
	}
}

func TestValidateProviderInputRejectsCloudMetadataHosts(t *testing.T) {
	for _, rawURL := range []string{
		"https://169.254.169.254/v1",
		"https://100.100.100.200/v1",
		"https://[fd00:ec2::254]/v1",
		"https://metadata.google.internal/v1",
	} {
		if _, err := validateProviderInput(uuid.New(), ProviderInput{Name: "bad", BaseURL: rawURL}); err == nil {
			t.Fatalf("expected metadata URL %s to be rejected", rawURL)
		}
	}
}

func TestGroupSkillSynthesisSessionsSkipsGroupMemoryPolicy(t *testing.T) {
	s1, s2 := uuid.New(), uuid.New()
	sessions := []Session{
		{ID: s1, MemoryPolicy: SessionMemoryGroup},
		{ID: s2, MemoryPolicy: SessionMemoryPrivate},
	}
	msgs := map[uuid.UUID][]Message{
		s1: {{ID: uuid.New(), Role: MessageUser, Content: "group msg"}},
		s2: {{ID: uuid.New(), Role: MessageUser, Content: "private msg"}},
	}
	groups, skipped := groupSkillSynthesisSessions(sessions, msgs)
	if skipped != 1 || len(groups) != 1 || len(groups[0].sessions) != 1 || groups[0].sessions[0].ID != s2 {
		t.Fatalf("groups=%+v skipped=%d", groups, skipped)
	}
}
