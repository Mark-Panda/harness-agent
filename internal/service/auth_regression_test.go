package service

import (
	"context"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/google/uuid"
)

type spyResetRepo struct {
	consumed int
}

func (s *spyResetRepo) CreatePasswordResetToken(context.Context, biz.PasswordResetToken, biz.OutboxEvent) error {
	return nil
}

func (s *spyResetRepo) ConsumePasswordResetToken(context.Context, []byte, time.Time) (uuid.UUID, error) {
	s.consumed++
	return uuid.New(), nil
}

// TestResetPasswordValidatesPasswordBeforeConsumingToken 验证新密码不合规范时不会提前烧毁一次性重置令牌。
func TestResetPasswordValidatesPasswordBeforeConsumingToken(t *testing.T) {
	fixture := newAuthServiceFixture(t)
	resets := &spyResetRepo{}
	fixture.service.resets = resets

	err := fixture.service.ResetPassword(context.Background(), "valid-opaque-reset-token-12345", "short")
	if err == nil {
		t.Fatalf("expected weak password error")
	}
	if resets.consumed != 0 {
		t.Fatalf("reset token was consumed %d times before password validation", resets.consumed)
	}
}
