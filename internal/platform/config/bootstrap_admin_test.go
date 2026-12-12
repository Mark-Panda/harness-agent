package config

import (
	"strings"
	"testing"
)

func TestBootstrapAdminConfigResolutionAndValidation(t *testing.T) {
	base, err := Load("../../../configs/config.yaml")
	if err != nil {
		// 填充环境变量后重新加载。
		t.Setenv("DATABASE_URL", "postgres://localhost/harness")
		t.Setenv("AUTH_DATABASE_URL", "postgres://localhost/harness_auth")
		t.Setenv("REDIS_ADDR", "localhost:6379")
		t.Setenv("JWT_SIGNING_KEY_ID", "dev")
		t.Setenv("JWT_SIGNING_KEY_SECRET", strings.Repeat("a", 32))
		t.Setenv("REFRESH_TOKEN_PEPPER", strings.Repeat("b", 32))
		t.Setenv("AUDIT_PSEUDONYM_KEY", strings.Repeat("c", 32))
		t.Setenv("CREDENTIAL_ENCRYPTION_KEY_ID", "dev")
		t.Setenv("CREDENTIAL_ENCRYPTION_KEY_SECRET", strings.Repeat("d", 32))
		base, err = Load("../../../configs/config.yaml")
		if err != nil {
			t.Fatalf("load dev config: %v", err)
		}
	}

	username, password, ok := base.Auth.BootstrapAdmin.Resolved("development")
	if !ok || username != DefaultBootstrapAdminUsername || password != DefaultBootstrapAdminPassword {
		t.Fatalf("dev bootstrap resolved = (%q, %q, %v)", username, password, ok)
	}

	// 非开发环境不允许使用默认开发密码或空密码。
	prod := *base
	prod.Environment = "staging"
	prod.Auth.BootstrapAdmin = BootstrapAdminConfig{Enabled: true, Username: "admin", Password: DefaultBootstrapAdminPassword}
	if err := prod.Validate(); err == nil || !strings.Contains(err.Error(), "development default") {
		t.Fatalf("staging default password error = %v", err)
	}

	prod.Auth.BootstrapAdmin = BootstrapAdminConfig{Enabled: true, Username: "admin", Password: "short"}
	if err := prod.Validate(); err == nil || !strings.Contains(err.Error(), "12 and 1024") {
		t.Fatalf("short password error = %v", err)
	}

	prod.Auth.BootstrapAdmin = BootstrapAdminConfig{Enabled: true, Username: "superadmin", Password: "CustomStrongProdPass!9988"}
	if err := prod.Validate(); err != nil {
		t.Fatalf("valid staging bootstrap admin error = %v", err)
	}

	prod.Auth.BootstrapAdmin = BootstrapAdminConfig{Enabled: false}
	if u, p, enabled := prod.Auth.BootstrapAdmin.Resolved("production"); enabled || u != "" || p != "" {
		t.Fatalf("disabled bootstrap resolved = (%q, %q, %v)", u, p, enabled)
	}
}
