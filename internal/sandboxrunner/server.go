// Package sandboxrunner 提供仓库内置的独立 Sandbox Runner 与高风险 MCP 代理 HTTP 服务。
// 服务实现 /health、/execute、/execute/mcp 与 /release 契约，配合 pkg/sandbox.Client 与 OpenSandboxRunner 使用。
package sandboxrunner

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/platform/observability"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

const (
	defaultMaxRequestBytes  int64 = 16 * 1024 * 1024
	defaultMaxResponseBytes int64 = 1024 * 1024
)

// MCPToolExecutor 抽象高风险 MCP 代理执行端口。
type MCPToolExecutor interface {
	ExecuteMCP(ctx context.Context, req sandbox.Request, idempotencyKey string) (sandbox.Response, error)
}

// Config 配置独立 Sandbox Runner HTTP 服务端。
type Config struct {
	// Token 入站 Bearer 认证令牌，必填。
	Token string
	// Runner 可选沙箱生命周期执行器（如 OpenSandboxRunner），承接 /execute 与 /release。
	Runner sandbox.LifecycleRunner
	// MCP 可选高风险 MCP 执行器，承接 /execute/mcp。
	MCP MCPToolExecutor
	// MaxRequestBytes 单次入站请求体最大字节数，默认 16MB。
	MaxRequestBytes int64
	// MaxResponseBytes 单次出站响应最大字节数，默认 1MB。
	MaxResponseBytes int64
	// Logger 结构化日志记录器。
	Logger *slog.Logger
}

// Server 实现 /health、/execute、/execute/mcp 与 /release HTTP 接口。
type Server struct {
	token            string
	runner           sandbox.LifecycleRunner
	mcp              MCPToolExecutor
	maxRequestBytes  int64
	maxResponseBytes int64
	logger           *slog.Logger
	mux              *http.ServeMux
	handler          http.Handler
}

// NewServer 校验认证令牌并构造 Sandbox Runner HTTP 处理器。
func NewServer(cfg Config) (*Server, error) {
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, fmt.Errorf("%w: sandbox runner auth token is required", sandbox.ErrInvalidConfig)
	}
	if cfg.Runner == nil && cfg.MCP == nil {
		return nil, fmt.Errorf("%w: sandbox runner requires at least one backend (opensandbox or mcp)", sandbox.ErrInvalidConfig)
	}
	maxReq := cfg.MaxRequestBytes
	if maxReq <= 0 {
		maxReq = defaultMaxRequestBytes
	}
	maxResp := cfg.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = defaultMaxResponseBytes
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		token:            token,
		runner:           cfg.Runner,
		mcp:              cfg.MCP,
		maxRequestBytes:  maxReq,
		maxResponseBytes: maxResp,
		logger:           logger,
		mux:              http.NewServeMux(),
	}
	s.mux.HandleFunc("/health", s.handleHealth)
	s.mux.HandleFunc("/execute", s.requireAuth(s.handleExecute))
	s.mux.HandleFunc("/execute/mcp", s.requireAuth(s.handleExecuteMCP))
	s.mux.HandleFunc("/release", s.requireAuth(s.handleRelease))
	s.mux.HandleFunc("/cleanup-bg", s.requireAuth(s.handleCleanupBG))
	s.mux.HandleFunc("/renew", s.requireAuth(s.handleRenew))
	s.handler = observability.TracingMiddleware(s.mux)
	return s, nil
}

// ServeHTTP 实现 http.Handler，提取入站 W3C traceparent 并向出站 MCP/沙箱调用透传。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"sandbox":     s.runner != nil,
		"mcp_proxy":   s.mcp != nil,
		"skill_ready": s.runner != nil && s.runner.SupportsSkillScripts(),
	})
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
			return
		}
		header := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(header, prefix) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
			return
		}
		presented := strings.TrimPrefix(header, prefix)
		if subtle.ConstantTimeCompare([]byte(presented), []byte(s.token)) != 1 {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid bearer token")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleExecute(w http.ResponseWriter, r *http.Request) {
	if s.runner == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "sandbox_unavailable", "sandbox backend is not configured")
		return
	}
	var req sandbox.Request
	if err := s.decodeJSON(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.MCP != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "MCP requests must use /execute/mcp")
		return
	}
	if req.SkillScript == nil {
		if !biz.IsBuiltinToolName(strings.TrimSpace(req.Tool)) {
			writeJSONError(w, http.StatusBadRequest, "unsupported_tool", "unregistered sandbox tool")
			return
		}
	} else if !s.runner.SupportsSkillScripts() {
		writeJSONError(w, http.StatusBadRequest, "unsupported_tool", "skill scripts are not supported by backend")
		return
	}
	resp, err := s.runner.Execute(r.Context(), req)
	if err != nil {
		s.writeExecutionError(w, "execute", err)
		return
	}
	s.writeSandboxResponse(w, resp)
}

func (s *Server) handleExecuteMCP(w http.ResponseWriter, r *http.Request) {
	if s.mcp == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "mcp_proxy_unavailable", "MCP proxy is not configured")
		return
	}
	var req sandbox.Request
	if err := s.decodeJSON(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.MCP == nil || strings.TrimSpace(req.Tool) != "" || req.SkillScript != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "complete mcp target without tool or skill_script is required")
		return
	}
	resp, err := s.mcp.ExecuteMCP(r.Context(), req, r.Header.Get("Idempotency-Key"))
	if err != nil {
		s.writeExecutionError(w, "execute_mcp", err)
		return
	}
	s.writeSandboxResponse(w, resp)
}

func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	var req sandbox.ReleaseRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.UserID == uuid.Nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "user_id is required")
		return
	}
	if s.runner == nil {
		writeJSON(w, http.StatusOK, map[string]any{"released": false})
		return
	}
	var err error
	if req.SessionID != nil && *req.SessionID != uuid.Nil {
		err = s.runner.ReleaseSession(r.Context(), req.UserID, *req.SessionID)
	} else {
		err = s.runner.ReleaseUser(r.Context(), req.UserID)
	}
	if err != nil {
		s.logger.Warn("sandbox release failed", "user_id", req.UserID, "error", err)
		writeJSONError(w, http.StatusBadGateway, "release_failed", "failed to release sandbox")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"released": true})
}

func (s *Server) handleCleanupBG(w http.ResponseWriter, r *http.Request) {
	var req sandbox.CleanupBackgroundRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.UserID == uuid.Nil || req.RunID == uuid.Nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "user_id and run_id are required")
		return
	}
	cleaner, ok := s.runner.(sandbox.BackgroundCleaner)
	if !ok || cleaner == nil {
		writeJSON(w, http.StatusOK, map[string]any{"cleaned": false})
		return
	}
	var sessionID uuid.UUID
	if req.SessionID != nil {
		sessionID = *req.SessionID
	}
	if err := cleaner.CleanupRunBackgroundCommands(r.Context(), req.UserID, sessionID, req.RunID); err != nil {
		s.logger.Warn("sandbox background cleanup failed", "user_id", req.UserID, "run_id", req.RunID, "error", err)
		writeJSONError(w, http.StatusBadGateway, "cleanup_failed", "failed to cleanup background commands")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleaned": true})
}

func (s *Server) handleRenew(w http.ResponseWriter, r *http.Request) {
	var req sandbox.RenewRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.UserID == uuid.Nil || req.SessionID == uuid.Nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "user_id and session_id are required")
		return
	}
	renewer, ok := s.runner.(sandbox.SessionRenewer)
	if !ok || renewer == nil {
		writeJSON(w, http.StatusOK, map[string]any{"renewed": false})
		return
	}
	if err := renewer.RenewSession(r.Context(), req.UserID, req.SessionID); err != nil {
		s.logger.Warn("sandbox renew failed", "user_id", req.UserID, "session_id", req.SessionID, "error", err)
		writeJSONError(w, http.StatusBadGateway, "renew_failed", "failed to renew sandbox session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"renewed": true})
}

func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	body := http.MaxBytesReader(w, r.Body, s.maxRequestBytes)
	defer func() { _ = body.Close() }()
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("decode request json: %v", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected trailing data in request body")
	}
	return nil
}

func (s *Server) writeSandboxResponse(w http.ResponseWriter, resp sandbox.Response) {
	encoded, err := json.Marshal(resp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "encode_error", "failed to encode sandbox response")
		return
	}
	if int64(len(encoded)) > s.maxResponseBytes {
		writeJSONError(w, http.StatusBadGateway, "response_too_large", "sandbox response exceeds limit")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

func (s *Server) writeExecutionError(w http.ResponseWriter, op string, err error) {
	s.logger.Warn("sandbox runner operation failed", "op", op, "error", err)
	switch {
	case errors.Is(err, sandbox.ErrInvalidConfig), errors.Is(err, ErrTargetInvalid):
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid sandbox request")
	case errors.Is(err, ErrTargetForbidden):
		writeJSONError(w, http.StatusForbidden, "target_forbidden", "target is disabled or fingerprint mismatch")
	case errors.Is(err, ErrTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "target_not_found", "target MCP server not found")
	case errors.Is(err, sandbox.ErrToolOutcomeUnknown):
		// 504 明确通知调用方工具副作用可能已发生，需进入人工对账流程。
		writeJSONError(w, http.StatusGatewayTimeout, "tool_outcome_unknown", "tool execution outcome is unknown")
	case errors.Is(err, sandbox.ErrResponseTooLarge):
		writeJSONError(w, http.StatusBadGateway, "response_too_large", "tool output exceeds size limit")
	default:
		// 仅明确携带 ErrToolNotDispatched 的 503 代表确定未派发/无副作用（如凭据解密失败、MCP 401/429 拒绝），
		// 其余未分类 503 保持不打标（fail-safe），由调用方保守按 ErrToolOutcomeUnknown 处理。
		if errors.Is(err, sandbox.ErrToolNotDispatched) {
			w.Header().Set(sandbox.HeaderOutcome, "known")
		}
		writeJSONError(w, http.StatusServiceUnavailable, "sandbox_unavailable", "sandbox backend is unavailable")
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error_code": code, "message": message})
}
