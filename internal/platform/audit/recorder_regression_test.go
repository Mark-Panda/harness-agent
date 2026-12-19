package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// TestHashEventCanonicalizesReformattedJSONB 验证写入前紧凑 JSON 与 PG jsonb 重排格式后计算出的事件哈希完全一致。
func TestHashEventCanonicalizesReformattedJSONB(t *testing.T) {
	id := uuid.New()
	now := time.Date(2030, time.May, 6, 1, 2, 3, 0, time.UTC)
	base := auditLogModel{
		PartitionID:      "2030-05",
		PartitionSeq:     1,
		EventID:          id,
		SchemaVersion:    schemaVersion,
		OccurredAt:       now,
		ActorType:        "user",
		ActorRef:         "actor-1",
		Action:           "agent.updated",
		ResourceType:     "agent",
		ResourceID:       "agent-1",
		Outcome:          "success",
		Source:           "app",
		SignatureVersion: 1,
	}

	compact := base
	compact.Metadata = datatypes.JSON([]byte(`{"provider":"openai","approval_mode":"auto","builtin_tools":["fs_read_file","shell_exec"]}`))

	pgReformatted := base
	pgReformatted.Metadata = datatypes.JSON([]byte(`{"approval_mode": "auto", "builtin_tools": ["fs_read_file", "shell_exec"], "provider": "openai"}`))

	h1 := hashEvent(compact)
	h2 := hashEvent(pgReformatted)
	if !bytes.Equal(h1, h2) {
		t.Fatalf("hash mismatch across JSONB reformatting: %x != %x", h1, h2)
	}
}

// TestSanitizeMetadataPreservesAuditContextFields 验证 field/role/actor_id/source 字段进入审计元数据。
func TestSanitizeMetadataPreservesAuditContextFields(t *testing.T) {
	raw, err := sanitizeMetadata(map[string]any{
		"field":    "password",
		"role":     "admin",
		"actor_id": "u-1",
		"source":   "web",
		"secret":   "drop-me",
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"field", "role", "actor_id", "source"} {
		if _, ok := got[key]; !ok {
			t.Fatalf("expected key %q to be preserved, got %#v", key, got)
		}
	}
	if _, ok := got["secret"]; ok {
		t.Fatalf("secret key must be dropped: %#v", got)
	}
}

// TestPurgeBeforeFullAndPartialPartitions 覆盖审计日志整分区清理与部分分区锚点保留。
func TestPurgeBeforeFullAndPartialPartitions(t *testing.T) {
	now := time.Date(2030, time.June, 1, 0, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	db, mock := newMockGormDB(t)
	rec := newTestRecorder(t, db, now)

	// nil tx 必须拒绝。
	if _, _, err := rec.PurgeBefore(context.Background(), nil, cutoff); err == nil {
		t.Fatalf("expected nil tx error")
	}

	// 两个过期分区：2029-01 全过期，2030-05 部分过期（第 5 条起保留，需写入 seq=4 边界锚点）。
	mock.ExpectQuery(`SELECT DISTINCT partition_id FROM "audit_logs"`).
		WithArgs(cutoff).
		WillReturnRows(sqlmock.NewRows([]string{"partition_id"}).AddRow("2029-01").AddRow("2030-05"))

	// 分区 2029-01：整分区过期。
	mock.ExpectExec(`SELECT pg_advisory_xact_lock\(hashtext\(\$1\)\)`).WithArgs("2029-01").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT partition_seq,prev_event_hash FROM "audit_logs"`).
		WithArgs("2029-01", cutoff, 1).
		WillReturnRows(sqlmock.NewRows([]string{"partition_seq", "prev_event_hash"}))
	mock.ExpectExec(`DELETE FROM audit_logs WHERE partition_id = \$1 AND occurred_at < \$2`).
		WithArgs("2029-01", cutoff).
		WillReturnResult(sqlmock.NewResult(0, 10))
	mock.ExpectExec(`DELETE FROM audit_checkpoints WHERE partition_id = \$1`).
		WithArgs("2029-01").
		WillReturnResult(sqlmock.NewResult(0, 2))

	// 分区 2030-05：部分过期，保留 seq>=5，写入 seq=4 边界检查点锚点。
	mock.ExpectExec(`SELECT pg_advisory_xact_lock\(hashtext\(\$1\)\)`).WithArgs("2030-05").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT partition_seq,prev_event_hash FROM "audit_logs"`).
		WithArgs("2030-05", cutoff, 1).
		WillReturnRows(sqlmock.NewRows([]string{"partition_seq", "prev_event_hash"}).AddRow(int64(5), []byte("prev-hash-4")))
	mock.ExpectExec(`DELETE FROM audit_checkpoints WHERE partition_id = \$1 AND partition_seq < \$2`).
		WithArgs("2030-05", int64(4)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT \* FROM "audit_checkpoints"`).
		WithArgs("2030-05", int64(4), 1).
		WillReturnError(gorm.ErrRecordNotFound)
	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO "audit_checkpoints"`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectExec(`DELETE FROM audit_logs WHERE partition_id = \$1 AND partition_seq < \$2`).
		WithArgs("2030-05", int64(5)).
		WillReturnResult(sqlmock.NewResult(0, 4))

	logsDeleted, cpDeleted, err := rec.PurgeBefore(context.Background(), db, cutoff)
	if err != nil {
		t.Fatalf("PurgeBefore() = %v", err)
	}
	if logsDeleted != 14 || cpDeleted != 3 {
		t.Fatalf("deleted logs=%d checkpoints=%d, want 14, 3", logsDeleted, cpDeleted)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}
