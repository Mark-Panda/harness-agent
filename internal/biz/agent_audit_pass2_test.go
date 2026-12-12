package biz

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/google/uuid"
)

type stubAuditRunsRepo struct {
	RunRepository
	items []Run
}

func (r *stubAuditRunsRepo) ListRuns(context.Context, uuid.UUID, uuid.UUID, int, string) (Page[Run], error) {
	return Page[Run]{Items: r.items}, nil
}

type stubAuditProviderRepo struct {
	providers map[uuid.UUID]Provider
	creds     map[uuid.UUID]ProviderCredential
}

func (r *stubAuditProviderRepo) GetProviderCredential(_ context.Context, id uuid.UUID) (Provider, ProviderCredential, error) {
	p, ok := r.providers[id]
	if !ok {
		return Provider{}, ProviderCredential{}, ErrResourceNotFound
	}
	return p, r.creds[id], nil
}

type stubAuditOpener struct {
	keys map[string][]byte
}

func (o *stubAuditOpener) Open(_ string, encrypted []byte) ([]byte, error) {
	if key, ok := o.keys[string(encrypted)]; ok {
		return key, nil
	}
	return []byte("key"), nil
}

type stubAuditRerankSource struct {
	providerID uuid.UUID
	modelName  string
}

func (s *stubAuditRerankSource) GetEnabledRerankModel(context.Context) (uuid.UUID, string, error) {
	return s.providerID, s.modelName, nil
}

type busyProviderLimiter struct {
	allow bool
	calls atomic.Int32
}

func (l *busyProviderLimiter) TryAcquire(context.Context, string) (func(), bool, error) {
	l.calls.Add(1)
	if !l.allow {
		return nil, false, nil
	}
	return func() {}, true, nil
}

func (l *busyProviderLimiter) Acquire(context.Context, string) (func(), error) {
	l.calls.Add(1)
	return func() {}, nil
}

func TestSummaryGeneratorShrinksChunkOnHTTP400ContextLengthExceeded(t *testing.T) {
	userID, sessionID, providerID, modelID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"prompt too long"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"压缩后的摘要"}}],"usage":{"prompt_tokens":4,"completion_tokens":5}}`)
	}))
	defer server.Close()

	runs := &stubAuditRunsRepo{
		items: []Run{{
			ModelPolicySnapshot: map[string]any{
				"min_context_tokens": 1_000_000,
				"candidates": []map[string]any{{
					"priority": 1, "model_id": modelID.String(), "provider_id": providerID.String(),
					"provider_base_url": server.URL, "remote_model_name": "m1",
					"context_window_tokens": 1_000_000, "max_output_tokens": 2048,
				}},
			},
		}},
	}
	providers := &stubAuditProviderRepo{
		providers: map[uuid.UUID]Provider{providerID: {ID: providerID, BaseURL: server.URL, Status: ProviderEnabled}},
		creds:     map[uuid.UUID]ProviderCredential{providerID: {KeyVersion: "v1", Encrypted: []byte("enc")}},
	}
	opener := &stubAuditOpener{keys: map[string][]byte{"enc": []byte("key")}}

	generator, err := NewSummaryLLMGenerator(runs, providers, opener, nil, nil, SummaryLLMConfig{})
	if err != nil {
		t.Fatalf("NewSummaryLLMGenerator() = %v", err)
	}
	res, err := generator.Summarize(context.Background(), userID, sessionID, "", []Message{
		{Role: MessageUser, Content: strings.Repeat("中文日志内容", 120)},
	})
	if err != nil || res.Text != "压缩后的摘要" {
		t.Fatalf("Summarize() = %#v, %v", res, err)
	}
	if calls.Load() < 2 {
		t.Fatalf("expected shrink retry after HTTP 400 context_length_exceeded, calls=%d", calls.Load())
	}
}

func TestResolveSessionModelsEnforcesDataRegionDisableThinkingAndFallback(t *testing.T) {
	userID, sessionID := uuid.New(), uuid.New()
	badRegionProvider, failingProvider, fallbackProvider := uuid.New(), uuid.New(), uuid.New()
	m1, m2, m3 := uuid.New(), uuid.New(), uuid.New()

	var badRegionHit atomic.Bool
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badRegionHit.Store(true)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer badServer.Close()

	var sawThinkingDisabledOnFail atomic.Bool
	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if thinking, ok := body["thinking"].(map[string]any); ok && thinking["type"] == "disabled" {
			sawThinkingDisabledOnFail.Store(true)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failServer.Close()

	var sawThinkingDisabledOnFallback atomic.Bool
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if thinking, ok := body["thinking"].(map[string]any); ok && thinking["type"] == "disabled" {
			sawThinkingDisabledOnFallback.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"facts\":[]}"}}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)
	}))
	defer okServer.Close()

	snapshot := map[string]any{
		"min_context_tokens": 1_000_000,
		"candidates": []map[string]any{
			{
				"priority": 1, "model_id": m1.String(), "provider_id": badRegionProvider.String(),
				"provider_base_url": badServer.URL, "remote_model_name": "m-bad-region",
				"context_window_tokens": 1_000_000, "max_output_tokens": 2048,
				"data_region": "us", "constraints": map[string]any{"data_region": "cn"},
			},
			{
				"priority": 2, "model_id": m2.String(), "provider_id": failingProvider.String(),
				"provider_base_url": failServer.URL, "remote_model_name": "m-fail",
				"context_window_tokens": 1_000_000, "max_output_tokens": 2048,
				"data_region": "cn", "constraints": map[string]any{"data_region": "cn"},
				"capabilities": map[string]any{"disable_thinking": true},
			},
			{
				"priority": 3, "model_id": m3.String(), "provider_id": fallbackProvider.String(),
				"provider_base_url": okServer.URL, "remote_model_name": "m-ok",
				"context_window_tokens": 1_000_000, "max_output_tokens": 2048,
				"data_region": "cn", "constraints": map[string]any{"data_region": "cn"},
				"capabilities": map[string]any{"disable_thinking": true},
			},
		},
	}

	runs := &stubAuditRunsRepo{items: []Run{{ModelPolicySnapshot: snapshot}}}
	providers := &stubAuditProviderRepo{
		providers: map[uuid.UUID]Provider{
			failingProvider:  {ID: failingProvider, BaseURL: failServer.URL, Status: ProviderEnabled},
			fallbackProvider: {ID: fallbackProvider, BaseURL: okServer.URL, Status: ProviderEnabled},
		},
		creds: map[uuid.UUID]ProviderCredential{
			failingProvider:  {KeyVersion: "v1", Encrypted: []byte("enc2")},
			fallbackProvider: {KeyVersion: "v1", Encrypted: []byte("enc3")},
		},
	}
	opener := &stubAuditOpener{keys: map[string][]byte{"enc2": []byte("key2"), "enc3": []byte("key3")}}

	summaryGen, err := NewSummaryLLMGenerator(runs, providers, opener, nil, nil, SummaryLLMConfig{})
	if err != nil {
		t.Fatalf("NewSummaryLLMGenerator() = %v", err)
	}
	if _, err := summaryGen.Summarize(context.Background(), userID, sessionID, "", []Message{{Role: MessageUser, Content: "hello"}}); err != nil {
		t.Fatalf("Summarize() fallback failed: %v", err)
	}
	if badRegionHit.Load() {
		t.Fatalf("non-compliant data_region candidate must be filtered out")
	}
	if !sawThinkingDisabledOnFail.Load() || !sawThinkingDisabledOnFallback.Load() {
		t.Fatalf("expected thinking.type=disabled to be sent on summary candidates")
	}

	factExt, err := NewFactLLMExtractor(runs, providers, opener, FactLLMConfig{})
	if err != nil {
		t.Fatalf("NewFactLLMExtractor() = %v", err)
	}
	limiter := &busyProviderLimiter{allow: true}
	factExt.WithLimiter(limiter)
	if _, err := factExt.Extract(context.Background(), userID, sessionID, []Message{{Role: MessageUser, Content: "我喜欢 Go"}}); err != nil {
		t.Fatalf("Extract() fallback failed: %v", err)
	}
	if limiter.calls.Load() < 2 {
		t.Fatalf("expected provider limiter to be invoked for each candidate attempt, got %d", limiter.calls.Load())
	}
}

func TestEmbeddingTruncatesOver32KBAndShrinksWithoutPoisoningHealth(t *testing.T) {
	providerID := uuid.New()
	var receivedLens []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		receivedLens = append(receivedLens, len(body.Input[0]))
		w.Header().Set("Content-Type", "application/json")
		// Simulate provider whose embedding token limit is smaller than 32KB on first try.
		if len(body.Input[0]) > 20*1024 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"input is too long"}}`)
			return
		}
		vec := make([]float32, EmbeddingDimension)
		vec[0] = 0.5
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "emb-1",
			"data":  []map[string]any{{"index": 0, "embedding": vec}},
			"usage": map[string]any{"prompt_tokens": 100},
		})
	}))
	defer server.Close()

	providers := &stubAuditProviderRepo{
		providers: map[uuid.UUID]Provider{providerID: {ID: providerID, BaseURL: server.URL, Status: ProviderEnabled}},
		creds:     map[uuid.UUID]ProviderCredential{providerID: {KeyVersion: "v1", Encrypted: []byte("enc")}},
	}
	opener := &stubAuditOpener{keys: map[string][]byte{"enc": []byte("key")}}

	gen, err := NewLLMEmbeddingGenerator(providers, opener, 5*time.Second)
	if err != nil {
		t.Fatalf("NewLLMEmbeddingGenerator() = %v", err)
	}
	index := EmbeddingIndex{Version: "v1", ProviderID: providerID, Model: "text-embedding-3-small", Dimension: EmbeddingDimension}

	// 48KB input (>32KB) must truncate before model.Client.Embed and shrink on HTTP 400 context_length_exceeded.
	huge := strings.Repeat("日志内容abcd", 6000)
	res, err := gen.Embed(context.Background(), index, []string{huge})
	if err != nil {
		t.Fatalf("Embed() = %v, want success after truncation/shrink", err)
	}
	if len(res.Vectors) != 1 || len(receivedLens) < 2 || receivedLens[0] > maxEmbeddingInputBytes {
		t.Fatalf("unexpected embedding lens = %v, vectors = %d", receivedLens, len(res.Vectors))
	}

	// Busy limiter returns ErrEmbeddingProviderBusy (retryable), never ErrEmbeddingModelUnavailable.
	gen.WithLimiter(&busyProviderLimiter{allow: false})
	_, err = gen.Embed(context.Background(), index, []string{"short"})
	if !errors.Is(err, ErrEmbeddingProviderBusy) || errors.Is(err, ErrEmbeddingModelUnavailable) {
		t.Fatalf("busy Embed() err = %v, want ErrEmbeddingProviderBusy only", err)
	}
}

func TestRerankerTruncatesOver32KBAndUsesProviderLimiter(t *testing.T) {
	providerID := uuid.New()
	var sawQueryLen, sawDocLen int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawQueryLen = len(body.Query)
		if len(body.Documents) > 0 {
			sawDocLen = len(body.Documents[0])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"rr-1","results":[{"index":0,"relevance_score":0.9}],"usage":{"prompt_tokens":12}}`)
	}))
	defer server.Close()

	providers := &stubAuditProviderRepo{
		providers: map[uuid.UUID]Provider{providerID: {ID: providerID, BaseURL: server.URL, Status: ProviderEnabled}},
		creds:     map[uuid.UUID]ProviderCredential{providerID: {KeyVersion: "v1", Encrypted: []byte("enc")}},
	}
	models := &stubAuditRerankSource{providerID: providerID, modelName: "bge-reranker"}
	opener := &stubAuditOpener{keys: map[string][]byte{"enc": []byte("key")}}

	reranker, err := NewLLMReranker(providers, models, opener, 5*time.Second)
	if err != nil {
		t.Fatalf("NewLLMReranker() = %v", err)
	}
	huge := strings.Repeat("超长文档内容", 10000)
	scores, _, err := reranker.RerankWithUsage(context.Background(), uuid.New(), huge, []string{huge})
	if err != nil || len(scores) != 1 || sawQueryLen > maxEmbeddingInputBytes || sawDocLen > maxEmbeddingInputBytes {
		t.Fatalf("RerankWithUsage() = %v, %v (queryLen=%d docLen=%d)", scores, err, sawQueryLen, sawDocLen)
	}

	reranker.WithLimiter(&busyProviderLimiter{allow: false})
	_, _, err = reranker.RerankWithUsage(context.Background(), uuid.New(), "q", []string{"doc"})
	if !errors.Is(err, ErrRerankProviderBusy) {
		t.Fatalf("busy RerankWithUsage() err = %v, want ErrRerankProviderBusy", err)
	}
}

func TestBuildMessagesSkipsHistoryCoveredBySummaryBoundary(t *testing.T) {
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	m1 := Message{ID: uuid.New(), Role: MessageUser, Content: "旧问题1", CreatedAt: base}
	m2 := Message{ID: uuid.New(), Role: MessageAssistant, Content: "旧回答1", CreatedAt: base.Add(time.Second)}
	m3 := Message{ID: uuid.New(), Role: MessageUser, Content: "最近问题", CreatedAt: base.Add(2 * time.Second)}
	m4 := Message{ID: uuid.New(), Role: MessageAssistant, Content: "最近回答", CreatedAt: base.Add(3 * time.Second)}
	trigger := Message{ID: uuid.New(), Role: MessageUser, Content: "当前问题", CreatedAt: base.Add(4 * time.Second)}

	endID := m2.ID
	endAt := m2.CreatedAt
	worker := &ExecutionWorker{
		// fakeSessionRepository returns newest-first like PostgreSQL ListMessages; reverse for ListMessages.
		sessions: fakeSessionRepository{messages: []Message{trigger, m4, m3, m2, m1}},
		summaries: fakeSummaryRepository{found: true, summary: SessionSummary{
			Version:            1,
			SummaryText:        "此前讨论了旧问题1并已解决",
			SourceEndMessageID: &endID,
			SourceEndAt:        &endAt,
		}},
		logger: slog.Default(),
	}
	run := Run{
		ID: uuid.New(), UserID: uuid.New(), SessionID: uuid.New(),
		TriggerMessageID: &trigger.ID, TriggerMessageAt: &trigger.CreatedAt,
	}
	messages, err := worker.buildMessages(context.Background(), run)
	if err != nil {
		t.Fatalf("buildMessages() = %v", err)
	}
	for _, msg := range messages {
		if msg.Role != react.RoleSystem && (strings.Contains(msg.Content, "旧问题1") || strings.Contains(msg.Content, "旧回答1")) {
			t.Fatalf("summarized message should not be sent verbatim again: %#v", messages)
		}
	}
	// Expect: system prompt, summary system message, m3, m4, trigger
	if len(messages) != 5 {
		t.Fatalf("len(messages) = %d, want 5: %#v", len(messages), messages)
	}
	if messages[2].Content != "最近问题" || messages[3].Content != "最近回答" || messages[4].Content != "当前问题" {
		t.Fatalf("recent messages mismatch: %#v", messages[2:])
	}
}

func TestBuiltinHTTPTransportIsShared(t *testing.T) {
	if builtinHTTPTransport() != builtinHTTPTransport() {
		t.Fatalf("expected builtinHTTPTransport() to reuse shared transport")
	}
}

func TestSkillExtractorPropagatesDisableThinkingAndUsesProviderLimiter(t *testing.T) {
	userID, policyID, modelID, providerID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var sawThinkingDisabled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if thinking, ok := body["thinking"].(map[string]any); ok && thinking["type"] == "disabled" {
			sawThinkingDisabled.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"should_create\":false}"}}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)
	}))
	defer server.Close()

	now := time.Now().UTC()
	settings := &fakeSkillSynthesisSettingsStore{
		items: map[uuid.UUID]UserSkillSynthesisSettings{
			userID: {UserID: userID, Enabled: true, ModelPolicyID: &policyID, ModelPolicyVersion: intPtr(1)},
		},
	}
	policies := &fakeSkillPolicyRepository{
		policies: map[uuid.UUID]ModelPolicy{
			policyID: {
				ID: policyID, Version: 1, Status: PolicyPublished, MinContextTokens: 1_000_000,
				Candidates: []PolicyCandidate{{Priority: 1, ModelID: modelID}},
			},
		},
		models: map[uuid.UUID]Model{
			modelID: {
				ID: modelID, ProviderID: providerID, Kind: ModelKindChat, Status: ModelEnabled,
				RemoteModelName: "thinking-model", ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096,
				Capabilities:       ModelCapabilities{DisableThinking: true},
				VerifiedAt:         &now,
				VerificationSource: "manual",
			},
		},
	}
	providers := &fakeSkillProviderCredentials{
		items: map[uuid.UUID]fakeSkillProviderCredential{
			providerID: {
				provider:   Provider{ID: providerID, BaseURL: server.URL, Status: ProviderEnabled},
				credential: ProviderCredential{KeyVersion: "v1", Encrypted: []byte("enc")},
			},
		},
	}
	extractor, err := NewSkillLLMExtractor(settings, policies, providers, skillLLMOpener{}, UserSkillLLMConfig{})
	if err != nil {
		t.Fatalf("NewSkillLLMExtractor() = %v", err)
	}
	sessionID := uuid.New()
	sessions := []Session{{ID: sessionID, UserID: userID, Title: "demo"}}
	msgs := map[uuid.UUID][]Message{sessionID: {{ID: uuid.New(), Role: MessageUser, Content: "帮我总结流程"}}}

	extractor.WithLimiter(&busyProviderLimiter{allow: false})
	_, err = extractor.Extract(context.Background(), userID, SkillSynthesisTarget{}, sessions, msgs, nil)
	if !errors.Is(err, ErrUserSkillProviderBusy) {
		t.Fatalf("busy Extract() = %v, want ErrUserSkillProviderBusy", err)
	}

	extractor.WithLimiter(&busyProviderLimiter{allow: true})
	_, err = extractor.Extract(context.Background(), userID, SkillSynthesisTarget{}, sessions, msgs, nil)
	if err != nil {
		t.Fatalf("Extract() = %v", err)
	}
	if !sawThinkingDisabled.Load() {
		t.Fatalf("expected SkillLLMExtractor to propagate DisableThinking")
	}
}

func intPtr(v int) *int { return &v }

var _ model.ConcurrencyLimiter = (*busyProviderLimiter)(nil)
