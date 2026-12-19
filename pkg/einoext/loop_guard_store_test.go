package einoext

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

type memoryLoopGuardStore struct {
	mu       sync.Mutex
	snapshot LoopGuardSnapshot
	exists   bool
}

func (s *memoryLoopGuardStore) Load(_ context.Context) (LoopGuardSnapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.exists {
		return LoopGuardSnapshot{}, false, nil
	}
	cp := LoopGuardSnapshot{
		Window:      append([]string(nil), s.snapshot.Window...),
		WarnedRound: make(map[string]int, len(s.snapshot.WarnedRound)),
		Round:       s.snapshot.Round,
	}
	for k, v := range s.snapshot.WarnedRound {
		cp.WarnedRound[k] = v
	}
	return cp, true, nil
}

func (s *memoryLoopGuardStore) Save(_ context.Context, snapshot LoopGuardSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshot = snapshot
	s.exists = true
	return nil
}

// TestLoopGuardPersistsAcrossResume 验证审批暂停或崩溃恢复后重建 LoopGuard 仍保留历史计数，不会归零绕过防死循环。
func TestLoopGuardPersistsAcrossResume(t *testing.T) {
	store := &memoryLoopGuardStore{}
	ctx := context.Background()

	// 第一次执行发出两次相同调用。
	g1 := NewLoopGuardWithStore(3, store)
	g1.AdvanceRound()
	if content, err := g1.checkToolCall(ctx, "shell_exec", `{"command":"ls"}`); err != nil || content != "" {
		t.Fatalf("call 1 = %q, %v", content, err)
	}
	g1.AdvanceRound()
	if content, err := g1.checkToolCall(ctx, "shell_exec", `{"command":"ls"}`); err != nil || content != "" {
		t.Fatalf("call 2 = %q, %v", content, err)
	}

	// 模拟审批恢复或 Worker 切换后新建 LoopGuard 实例（同一 Redis Key）。
	g2 := NewLoopGuardWithStore(3, store)
	g2.AdvanceRound()
	content, err := g2.checkToolCall(ctx, "shell_exec", `{"command":"ls"}`)
	if err != nil || content == "" {
		t.Fatalf("call 3 after resume should warn, got content=%q err=%v", content, err)
	}
	g2.AdvanceRound()
	if _, err := g2.checkToolCall(ctx, "shell_exec", `{"command":"ls"}`); !errors.Is(err, react.ErrToolLoop) {
		t.Fatalf("call 4 after resume should return ErrToolLoop, got %v", err)
	}
}
