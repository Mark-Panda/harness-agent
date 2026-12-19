package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func newBackupMockDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	return db, mock
}

// TestCaptureStatsAndVerifyWithMockDB 覆盖 CaptureStats 的表计数、RLS、扩展、向量类型、迁移状态与业务一致性检查。
func TestCaptureStatsAndVerifyWithMockDB(t *testing.T) {
	if _, err := CaptureStats(context.Background(), nil); err == nil {
		t.Fatalf("expected error for nil db")
	}

	db, mock := newBackupMockDB(t)
	mock.MatchExpectationsInOrder(false)

	mock.ExpectQuery(`SELECT tablename FROM pg_tables`).
		WillReturnRows(sqlmock.NewRows([]string{"tablename"}).AddRow("users").AddRow("sessions"))
	mock.ExpectQuery(`SELECT count\(\*\) FROM "users"`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))
	mock.ExpectQuery(`SELECT count\(\*\) FROM "sessions"`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(7)))
	mock.ExpectQuery(`SELECT c\.relname FROM pg_class`).
		WillReturnRows(sqlmock.NewRows([]string{"relname"}).AddRow("sessions"))
	mock.ExpectQuery(`SELECT count\(\*\) FROM pg_policies`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(12)))
	mock.ExpectQuery(`SELECT extname, extversion FROM pg_extension`).
		WillReturnRows(sqlmock.NewRows([]string{"extname", "extversion"}).AddRow("vector", "0.8.7"))
	mock.ExpectQuery(`SELECT udt_name FROM information_schema\.columns`).
		WillReturnRows(sqlmock.NewRows([]string{"udt_name"}).AddRow("vector"))
	mock.ExpectQuery(`SELECT version, dirty FROM schema_migrations`).
		WillReturnRows(sqlmock.NewRows([]string{"version", "dirty"}).AddRow(int64(95), false))
	for range businessCheckQueries {
		mock.ExpectQuery(`SELECT count\(\*\)`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	}

	stats, err := CaptureStats(context.Background(), db)
	if err != nil {
		t.Fatalf("CaptureStats() = %v", err)
	}
	if stats.TableCounts["users"] != 3 || stats.TableCounts["sessions"] != 7 || stats.RLSPolicyCount != 12 || stats.Extensions["vector"] != "0.8.7" || stats.VectorEmbeddingType != "vector" || stats.MigrationVersion != 95 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// Verify 校验哈希不匹配与版本非法路径。
	dir := t.TempDir()
	plainPath := filepath.Join(dir, "plain.sql")
	cipherPath := filepath.Join(dir, "cipher.enc")
	_ = os.WriteFile(plainPath, []byte("sql-dump"), 0o600)
	_ = os.WriteFile(cipherPath, []byte("enc-dump"), 0o600)

	plainHash, err := HashFile(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	cipherHash, err := HashFile(cipherPath)
	if err != nil {
		t.Fatal(err)
	}
	m := Manifest{
		Version:          2,
		PlaintextSHA256:  plainHash,
		CiphertextSHA256: cipherHash,
		Stats:            stats,
	}
	if err := Verify(context.Background(), db, m, plainPath, cipherPath); err == nil {
		t.Fatalf("expected unsupported manifest version error")
	}
	m.Version = 1
	m.PlaintextSHA256 = "mismatch"
	if err := Verify(context.Background(), db, m, plainPath, cipherPath); err == nil {
		t.Fatalf("expected plaintext hash mismatch error")
	}
	m.PlaintextSHA256 = plainHash
	m.CiphertextSHA256 = "mismatch"
	if err := Verify(context.Background(), db, m, plainPath, cipherPath); err == nil {
		t.Fatalf("expected ciphertext hash mismatch error")
	}
}
