package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/google/uuid"
)

// idempotencyKeyHeader 是客户端提供幂等键的请求头。
const idempotencyKeyHeader = "Idempotency-Key"

// maxIdempotentBodyBytes 限制参与指纹计算的请求体大小，覆盖 12 MiB 技能包上传及 multipart 开销。
const maxIdempotentBodyBytes = 13 * 1024 * 1024

// idempotencyStoreTimeout 限制完成落库的等待时间，避免连接异常时长期占用请求。
const idempotencyStoreTimeout = 5 * time.Second

// withIdempotency 包装写接口：按 Idempotency-Key 做指纹校验、并发生效与结果回放。
func withIdempotency(service *biz.IdempotencyService, resourceType string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get(idempotencyKeyHeader))
		if service == nil || key == "" {
			next(w, r)
			return
		}
		principal, ok := biz.PrincipalFromContext(r.Context())
		if !ok || principal.UserID == uuid.Nil {
			writeErrorCode(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		// 读取请求体用于指纹计算后原样恢复，保证业务处理逻辑不受影响。
		body, err := io.ReadAll(io.LimitReader(r.Body, maxIdempotentBodyBytes+1))
		if err != nil || len(body) > maxIdempotentBodyBytes {
			writeErrorCode(w, http.StatusBadRequest, "invalid_json")
			return
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		hash := sha256.Sum256([]byte(r.Method + "\n" + r.URL.Path + "\n" + r.URL.RawQuery + "\n" + string(body)))
		outcome, err := service.Begin(r.Context(), principal.UserID, key, resourceType, hash[:])
		if err != nil {
			writeIdempotencyError(w, err)
			return
		}
		if outcome.Replay {
			w.Header().Set("Idempotency-Replayed", "true")
			if outcome.Status == http.StatusNoContent || len(outcome.Body) == 0 {
				w.WriteHeader(outcome.Status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(outcome.Status)
			_, _ = w.Write(outcome.Body)
			return
		}

		recorder := &idempotentResponseWriter{header: make(http.Header), status: http.StatusOK}
		settled := false
		defer func() {
			if !settled {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), idempotencyStoreTimeout)
				defer cancel()
				_ = service.Fail(cleanupCtx, principal.UserID, key)
			}
		}()
		next(recorder, r)
		resourceID := responseResourceID(recorder.body.Bytes())
		// 业务已执行完毕，结束标记必须落库：使用不随客户端断开取消的上下文，
		// 否则客户端提前断开会把已成功的写操作标记为失败，重试时重复创建资源。
		storeCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), idempotencyStoreTimeout)
		defer cancel()
		if recorder.status >= 200 && recorder.status < 300 {
			// 成功结果必须落库后才能回放；落库失败时返回 500，避免客户端误以为已持久化。
			if err := service.Complete(storeCtx, principal.UserID, key, recorder.status, recorder.body.Bytes(), resourceID); err != nil {
				// 释放占位，避免键永久停留在 in_progress 导致同键重试一直被拒绝。
				_ = service.Fail(storeCtx, principal.UserID, key)
				settled = true
				writeErrorCode(w, http.StatusInternalServerError, "idempotency_store_failed")
				return
			}
			settled = true
		} else {
			_ = service.Fail(storeCtx, principal.UserID, key)
			settled = true
		}
		for name, values := range recorder.header {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.WriteHeader(recorder.status)
		_, _ = w.Write(recorder.body.Bytes())
	}
}

// idempotentResponseWriter 捕获下游响应，用于完成后持久化并统一写出。
type idempotentResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

// Header 返回可写响应头。
func (w *idempotentResponseWriter) Header() http.Header { return w.header }

// WriteHeader 记录下游状态码。
func (w *idempotentResponseWriter) WriteHeader(status int) { w.status = status }

// Write 记录下游响应体。
func (w *idempotentResponseWriter) Write(value []byte) (int, error) {
	return w.body.Write(value)
}

// writeIdempotencyError 映射幂等错误到 HTTP。
func writeIdempotencyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, biz.ErrIdempotencyConflict):
		writeErrorCode(w, http.StatusConflict, "idempotency_conflict")
	case errors.Is(err, biz.ErrForbidden):
		writeErrorCode(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, biz.ErrInvalidConfig):
		writeErrorCode(w, http.StatusBadRequest, "invalid_idempotency_key")
	default:
		writeErrorCode(w, http.StatusInternalServerError, "internal_error")
	}
}

// responseResourceID 从响应 JSON 中提取资源 id，用于审计关联；缺失时返回空串。
func responseResourceID(body []byte) string {
	var envelope struct {
		ID string `json:"id"`
	}
	if len(body) == 0 || json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	if envelope.ID == "" {
		return ""
	}
	if _, err := uuid.Parse(envelope.ID); err != nil {
		return ""
	}
	return envelope.ID
}
