package biz_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/google/uuid"
)

type stubAdminCounter struct {
	count int64
}

func (s stubAdminCounter) CountActiveAdmins(context.Context) (int64, error) {
	return s.count, nil
}

type stubDeletionRepo struct {
	biz.DeletionRepository
	created bool
}

func (r *stubDeletionRepo) Create(_ context.Context, req biz.DeletionRequest, _ biz.OutboxEvent) (biz.DeletionRequest, error) {
	r.created = true
	return req, nil
}

type stubDeletionSessions struct {
	biz.SessionRepository
}

func TestRequestAccountDeletionProtectsLastActiveAdmin(t *testing.T) {
	repo := &stubDeletionRepo{}
	svc, err := biz.NewDeletionService(repo, stubDeletionSessions{}, nil, func() time.Time { return time.Now().UTC() })
	if err != nil {
		t.Fatal(err)
	}
	svc.WithActiveAdminCounter(stubAdminCounter{count: 1})

	admin := biz.Principal{UserID: uuid.New(), Role: biz.RoleAdmin}
	if _, err := svc.RequestAccountDeletion(context.Background(), admin, "web"); !errors.Is(err, biz.ErrInvalidConfig) {
		t.Fatalf("last admin deletion error = %v, want ErrInvalidConfig", err)
	}
	if repo.created {
		t.Fatal("last admin deletion should not persist request")
	}

	// 普通用户不受管理员人数限制影响。
	regular := biz.Principal{UserID: uuid.New(), Role: biz.RoleUser}
	if _, err := svc.RequestAccountDeletion(context.Background(), regular, "web"); err != nil {
		t.Fatalf("regular user deletion error = %v", err)
	}
	if !repo.created {
		t.Fatal("regular user deletion request was not created")
	}

	// 存在多名管理员时允许管理员注销本人账号。
	repo.created = false
	svc.WithActiveAdminCounter(stubAdminCounter{count: 2})
	if _, err := svc.RequestAccountDeletion(context.Background(), admin, "web"); err != nil {
		t.Fatalf("non-last admin deletion error = %v", err)
	}
	if !repo.created {
		t.Fatal("non-last admin deletion request was not created")
	}
}
