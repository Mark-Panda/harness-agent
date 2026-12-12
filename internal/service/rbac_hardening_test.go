package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/service/mocks"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"
)

type countingUserRepo struct {
	*mocks.MockUserRepository
	activeAdmins int64
}

func (c *countingUserRepo) CountActiveAdmins(context.Context) (int64, error) {
	return c.activeAdmins, nil
}

func TestEnsureBootstrapAdminIsIdempotent(t *testing.T) {
	fixture := newAuthServiceFixture(t)
	fixture.users.EXPECT().GetUserByNormalizedUsername(gomock.Any(), "admin").Return(biz.User{}, biz.ErrUserNotFound)
	fixture.users.EXPECT().CreateUser(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, user biz.User, event biz.OutboxEvent) (biz.User, error) {
			if user.Username != "admin" || user.Role != biz.RoleAdmin || user.Status != biz.UserStatusActive {
				t.Fatalf("unexpected bootstrap user: %#v", user)
			}
			if event.EventType != "auth.admin.bootstrapped" {
				t.Fatalf("unexpected audit event: %#v", event)
			}
			return user, nil
		},
	)
	created, err := fixture.service.EnsureBootstrapAdmin(context.Background(), "Admin", "HarnessAdmin!2026")
	if err != nil || !created {
		t.Fatalf("first EnsureBootstrapAdmin = (%v, %v), want (true, nil)", created, err)
	}

	fixture.users.EXPECT().GetUserByNormalizedUsername(gomock.Any(), "admin").Return(biz.User{
		ID: uuid.New(), Username: "admin", Role: biz.RoleAdmin, Status: biz.UserStatusActive,
	}, nil)
	created, err = fixture.service.EnsureBootstrapAdmin(context.Background(), "admin", "HarnessAdmin!2026")
	if err != nil || created {
		t.Fatalf("second EnsureBootstrapAdmin = (%v, %v), want (false, nil)", created, err)
	}

	// 库中尚无活跃管理员且同名活跃用户已存在时，保留其密码并提升为管理员。
	repo := &countingUserRepo{MockUserRepository: fixture.users, activeAdmins: 0}
	fixture.service.users = repo
	existingID := uuid.New()
	fixture.users.EXPECT().GetUserByNormalizedUsername(gomock.Any(), "admin").Return(biz.User{
		ID: existingID, Username: "admin", Role: biz.RoleUser, Status: biz.UserStatusActive,
	}, nil)
	fixture.users.EXPECT().UpdateUserRole(gomock.Any(), existingID, biz.RoleAdmin, gomock.Any()).Return(nil)
	promoted, err := fixture.service.EnsureBootstrapAdmin(context.Background(), "admin", "HarnessAdmin!2026")
	if err != nil || !promoted {
		t.Fatalf("promote EnsureBootstrapAdmin = (%v, %v), want (true, nil)", promoted, err)
	}
}

func TestAdminSelfDisableAndLastAdminProtection(t *testing.T) {
	fixture := newAuthServiceFixture(t)
	repo := &countingUserRepo{MockUserRepository: fixture.users, activeAdmins: 1}
	fixture.service.users = repo

	adminA := biz.Principal{UserID: uuid.New(), Role: biz.RoleAdmin}
	adminB := biz.User{ID: uuid.New(), Username: "admin_b", Role: biz.RoleAdmin, Status: biz.UserStatusActive, CredentialVersion: 1}

	// 管理员不能禁用自己。
	if err := fixture.service.SetUserStatus(context.Background(), adminA, adminA.UserID, biz.UserStatusDisabled, "oops"); !errors.Is(err, biz.ErrInvalidConfig) {
		t.Fatalf("self disable error = %v, want ErrInvalidConfig", err)
	}

	// 仅剩 1 名活跃管理员时，不允许禁用或降级。
	fixture.users.EXPECT().GetUserByID(gomock.Any(), adminB.ID).Return(adminB, nil).Times(2)
	if err := fixture.service.SetUserStatus(context.Background(), adminA, adminB.ID, biz.UserStatusDisabled, "disable"); !errors.Is(err, biz.ErrInvalidConfig) {
		t.Fatalf("last admin disable error = %v, want ErrInvalidConfig", err)
	}
	if err := fixture.service.SetUserRole(context.Background(), adminA, adminB.ID, biz.RoleUser, "demote"); !errors.Is(err, biz.ErrInvalidConfig) {
		t.Fatalf("last admin demote error = %v, want ErrInvalidConfig", err)
	}

	// 存在 2 名以上活跃管理员时允许降级，并立即撤销目标用户所有令牌。
	repo.activeAdmins = 2
	fixture.users.EXPECT().GetUserByID(gomock.Any(), adminB.ID).Return(adminB, nil)
	fixture.users.EXPECT().UpdateUserRole(gomock.Any(), adminB.ID, biz.RoleUser, gomock.Any()).Return(nil)
	fixture.tokens.EXPECT().RevokeAllUserTokens(gomock.Any(), adminB.ID, gomock.Any(), gomock.Any()).Return(nil)
	if err := fixture.service.SetUserRole(context.Background(), adminA, adminB.ID, biz.RoleUser, "handover"); err != nil {
		t.Fatalf("demote with 2 admins error = %v", err)
	}
}
