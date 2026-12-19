package observability

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
)

// TestInitTracingAndAnnotateSpanUser 验证 InitTracing 安装真实 SDK TracerProvider 并支持按 user_id 打标。
func TestInitTracingAndAnnotateSpanUser(t *testing.T) {
	shutdown, err := InitTracing(context.Background(), TracingOptions{
		ServiceName: "harness-test",
		Environment: "test",
		SampleRatio: 1.0,
	})
	if err != nil {
		t.Fatalf("InitTracing() = %v", err)
	}
	defer func() {
		if err := shutdown(context.Background()); err != nil {
			t.Fatalf("shutdown() = %v", err)
		}
	}()

	ctx, span := otel.Tracer("test").Start(context.Background(), "op")
	if !span.IsRecording() {
		t.Fatalf("expected SDK span to be recording")
	}
	AnnotateSpanUser(ctx, "user-123")
	span.End()
}

// TestNormalizeToolMetricLabel 验证动态 MCP 工具名被归并，内置与技能工具名保持可读。
func TestNormalizeToolMetricLabel(t *testing.T) {
	cases := map[string]string{
		"shell_exec":        "shell_exec",
		"http_request":      "http_request",
		"fs_read_file":      "fs_read_file",
		"skill_run_script":  "skill_run_script",
		"mcp__srv__dynamic": "mcp_tool",
		"arbitrary_custom":  "custom_tool",
		"":                  "unknown",
	}
	for input, want := range cases {
		if got := NormalizeToolMetricLabel(input); got != want {
			t.Errorf("NormalizeToolMetricLabel(%q) = %q, want %q", input, got, want)
		}
	}
}
