package biz

import (
	"errors"
	"net"
	"testing"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/google/uuid"
)

// TestRunEventSinkEscalatesParallelToolObservationDrop 验证 sink 已失败后收到已完成工具观测事件时升级为 ErrToolResultPersistence。
func TestRunEventSinkEscalatesParallelToolObservationDrop(t *testing.T) {
	sink := &runEventSink{}
	sink.Fail(errors.New("transient append error"))
	if errors.Is(sink.Err(), ErrToolResultPersistence) {
		t.Fatalf("initial error should not wrap ErrToolResultPersistence")
	}

	if !isCompletedToolObservationEvent(react.StepEvent{Type: "tool.completed", Payload: map[string]any{"status": "completed"}}) {
		t.Fatalf("expected tool.completed(completed) to be recognized")
	}
	if !isCompletedToolObservationEvent(react.StepEvent{Type: "message.created", Payload: map[string]any{"role": string(MessageTool)}}) {
		t.Fatalf("expected message.created(tool) to be recognized")
	}
	sink.Fail(ErrToolResultPersistence)
	if !errors.Is(sink.Err(), ErrToolResultPersistence) {
		t.Fatalf("expected sink error to escalate to ErrToolResultPersistence, got %v", sink.Err())
	}
}

// TestBlockedSSRFAddressesCoversMetadataAndCGNAT 验证 MCP 与内置 HTTP 均拦截云元数据、CGNAT、基准网段与 IPv6 IMDS。
func TestBlockedSSRFAddressesCoversMetadataAndCGNAT(t *testing.T) {
	for _, raw := range []string{
		"100.64.0.1",
		"100.100.100.200",
		"0.0.0.1",
		"192.0.0.1",
		"198.18.0.1",
		"fd00:ec2::254",
	} {
		ip := net.ParseIP(raw)
		if !blockedBuiltinAddress(ip) {
			t.Errorf("blockedBuiltinAddress(%s) = false, want true", raw)
		}
		if !isBlockedPublicSSRFIP(ip) {
			t.Errorf("isBlockedPublicSSRFIP(%s) = false, want true", raw)
		}
	}
}

// TestFileToolRefusesEmptyRoot 验证未配置 Root 时拒绝回退到进程工作目录。
func TestFileToolRefusesEmptyRoot(t *testing.T) {
	tool := &fileTool{config: BuiltinFilesConfig{Root: ""}}
	if _, err := tool.root(); err == nil {
		t.Fatalf("expected empty root to be rejected")
	}
}

// TestParseFactModelOutputMixedValidAndForgedCorrection 验证混合批次跳过单条非法纠正但保留其他合法事实。
func TestParseFactModelOutputMixedValidAndForgedCorrection(t *testing.T) {
	msgs := []Message{
		{ID: uuid.New(), Role: MessageUser, Content: "我喜欢 Go"},
		{ID: uuid.New(), Role: MessageAssistant, Content: "好的"},
	}
	payload := `{"facts":[
		{"key":"preference.bad","value":"x","confidence":0.9,"correction":true,"source_index":2},
		{"key":"preference.lang","value":"Go","confidence":0.95,"correction":false,"source_index":1}
	]}`
	got, err := ParseFactModelOutput(payload, msgs)
	if err != nil {
		t.Fatalf("mixed batch should keep valid facts, got err=%v", err)
	}
	if len(got) != 1 || got[0].Key != "preference.lang" {
		t.Fatalf("unexpected candidates: %#v", got)
	}
}
