package biz

import (
	"encoding/json"
	"regexp"
	"strings"
)

// ExecutionRedactionVersion identifies payloads sanitized before storage.
const ExecutionRedactionVersion = 2

var executionSecretAssignment = regexp.MustCompile(`(?i)(\b(?:password|passwd|client[_-]?secret|secret|access[_-]?token|refresh[_-]?token|token|authorization|api[_-]?key|credential|private[_-]?key|access[_-]?key|set[_-]?cookie|cookie)["']?\s*[:=]\s*)(?:\[REDACTED\]|"(?:[^"\\]|\\.)*(?:"|$)|'(?:[^'\\]|\\.)*(?:'|$)|(?:(?:Bearer|Basic|Token)[ \t]+)?[^,}\]\s]+)`)

// RedactExecutionText removes structured and text-form credentials from an audit copy.
// Tool arguments and results passed to the caller are kept separate from this copy.
func RedactExecutionText(text string) string {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if json.Valid([]byte(trimmed)) {
			decoder := json.NewDecoder(strings.NewReader(trimmed))
			decoder.UseNumber()
			var value any
			if decoder.Decode(&value) == nil {
				// Re-encode even if no parsed value changed. The original can contain
				// duplicate keys that the decoder discarded.
				if encoded, err := json.Marshal(redactExecutionValue(value)); err == nil {
					return string(encoded)
				}
			}
		}
	}
	return RedactExportText(executionSecretAssignment.ReplaceAllString(text, "${1}"+exportRedactedMarker))
}

// The decoder owns its values, so changing them never affects the tool transcript.
func redactExecutionValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			normalized := strings.ToLower(strings.ReplaceAll(key, "-", "_"))
			if isExportSensitiveKey(normalized) || normalized == "privatekey" || normalized == "accesskey" || normalized == "cookie" || normalized == "set_cookie" {
				typed[key] = exportRedactedMarker
				continue
			}
			typed[key] = redactExecutionValue(item)
		}
		return typed
	case []any:
		for index, item := range typed {
			typed[index] = redactExecutionValue(item)
		}
		return typed
	case string:
		return RedactExecutionText(typed)
	default:
		return value
	}
}

func captureExecutionText(text string, maximum int64) (string, bool) {
	return truncatePayloadText(RedactExecutionText(text), maximum)
}

// RedactApprovalJSON 对审批入参或结果执行脱敏与体积封顶，确保对外 API 与审计视图绝不泄露明文凭证或返回无界 JSON。
func RedactApprovalJSON(raw json.RawMessage, maximum int64) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	if maximum <= 0 {
		maximum = 64 * 1024
	}
	redacted := RedactExecutionText(string(raw))
	if int64(len(redacted)) <= maximum && json.Valid([]byte(redacted)) {
		return json.RawMessage(redacted)
	}
	preview, _ := truncatePayloadText(redacted, maximum)
	encoded, err := json.Marshal(map[string]any{
		"truncated":           true,
		"original_size_bytes": len(raw),
		"preview":             preview,
	})
	if err != nil {
		return json.RawMessage(`{"truncated":true}`)
	}
	return json.RawMessage(encoded)
}

// boundApprovalResultJSON 在审批工具结果落库前限制最大字节数，防止单次大输出打爆 PostgreSQL JSONB 列。
func boundApprovalResultJSON(raw json.RawMessage, maximum int64) json.RawMessage {
	if len(raw) == 0 || maximum <= 0 || int64(len(raw)) <= maximum {
		return raw
	}
	preview, _ := truncatePayloadText(string(raw), maximum)
	encoded, err := json.Marshal(map[string]any{
		"truncated":           true,
		"original_size_bytes": len(raw),
		"preview":             preview,
	})
	if err != nil {
		return json.RawMessage(`{"truncated":true}`)
	}
	return json.RawMessage(encoded)
}
