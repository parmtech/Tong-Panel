//go:build !tongdev

package main

import (
	"context"
	"io"
	"log"
	"strings"
	"testing"
)

// The D2 gate (default builds only): a set TONG_DEV_TOKEN must fail
// production startup, exactly as it fails the development path. The
// production server never receives dev keys, so this is the refusal
// itself — there is no "dev token ignored" path.
func TestProductionDaemonRefusesDevToken(t *testing.T) {
	port := freeLoopbackPort(t)
	configPath, _, _ := writeProductionFixture(t, port, defaultProductionFixtureOptions())
	setProductionEnv(t, configPath)
	t.Setenv("TONG_DEV_TOKEN", "development-token-for-tongpanel-only-123456789")
	err := runDevelopmentDaemon(context.Background(), log.New(io.Discard, "", 0))
	if err == nil {
		t.Fatal("production daemon started with TONG_DEV_TOKEN set")
	}
	if !strings.Contains(err.Error(), "dev tokens are not available") {
		t.Fatalf("dev-token error does not name the D2 gate: %v", err)
	}
}
