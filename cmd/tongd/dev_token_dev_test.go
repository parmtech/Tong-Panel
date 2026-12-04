//go:build tongdev

package main

import (
	"strings"
	"testing"

	"github.com/parmtech/tong-panel/internal/rbac"
)

// Dev build (-tags tongdev): the loader accepts a valid token and
// mints the local-dev Owner store, exactly as the old inline block
// did; a short token still fails without disclosing its value.
func TestLoadDevTokenKeysDevBuild(t *testing.T) {
	token := "a-valid-looking-dev-token-that-is-long-enough-1234"
	t.Setenv("TONG_DEV_TOKEN", token)
	keys, err := loadDevTokenKeys()
	if err != nil || keys == nil {
		t.Fatalf("valid token: got keys=%v err=%v, want a store", keys, err)
	}
	principal, ok := keys.Check("Bearer " + token)
	if !ok || principal.UserID != "local-dev" || principal.TenantID != "dev-tenant" || principal.Role != rbac.Owner {
		t.Fatalf("dev store did not authenticate the token as local-dev owner: %+v, %v", principal, ok)
	}
	if _, ok := keys.Check("Bearer wrong-token-that-is-also-long-enough-1234"); ok {
		t.Fatal("dev store accepted a wrong token")
	}
}

func TestLoadDevTokenKeysDevBuildRejectsShortToken(t *testing.T) {
	t.Setenv("TONG_DEV_TOKEN", "short")
	keys, err := loadDevTokenKeys()
	if keys != nil || err == nil || !strings.Contains(err.Error(), ">= 32 characters") {
		t.Fatalf("short token: got keys=%v err=%v, want the length error", keys, err)
	}
	if strings.Contains(err.Error(), "short") {
		t.Fatal("error disclosed the token value")
	}
}

func TestLoadDevTokenKeysDevBuildUnsetMeansNoKeys(t *testing.T) {
	t.Setenv("TONG_DEV_TOKEN", "")
	keys, err := loadDevTokenKeys()
	if keys != nil || err != nil {
		t.Fatalf("unset token: got keys=%v err=%v, want nil, nil", keys, err)
	}
}
