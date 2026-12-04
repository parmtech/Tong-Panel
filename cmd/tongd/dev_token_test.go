//go:build !tongdev

package main

import (
	"errors"
	"strings"
	"testing"
)

// Production build: dev tokens cannot be enabled at all. A set
// TONG_DEV_TOKEN fails startup fast (D2 gate), and an unset one
// means no dev authentication.
func TestLoadDevTokenKeysProductionBuildRefusesSetToken(t *testing.T) {
	for _, value := range []string{
		"a-valid-looking-dev-token-that-is-long-enough-1234",
		"short",
	} {
		t.Setenv("TONG_DEV_TOKEN", value)
		keys, err := loadDevTokenKeys()
		if keys != nil || !errors.Is(err, errDevTokenUnavailableInBuild) {
			t.Fatalf("token %q: got keys=%v err=%v, want refusal", value, keys, err)
		}
		if strings.Contains(err.Error(), value) {
			t.Fatal("refusal disclosed the token value")
		}
	}
}

func TestLoadDevTokenKeysProductionBuildUnsetMeansNoKeys(t *testing.T) {
	t.Setenv("TONG_DEV_TOKEN", "")
	keys, err := loadDevTokenKeys()
	if keys != nil || err != nil {
		t.Fatalf("unset token: got keys=%v err=%v, want nil, nil", keys, err)
	}
}
