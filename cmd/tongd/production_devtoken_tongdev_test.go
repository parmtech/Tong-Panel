//go:build tongdev

package main

import (
	"net/http"
	"testing"
	"time"
)

// In a -tags tongdev build the dev-token loader CAN mint keys, so
// the production path must still never serve them: it discards the
// loader's keys and builds the server with Keys: nil. This test
// proves that invariant — a dev bearer token on the production
// daemon is a 401, not an Owner session.
func TestProductionDaemonIgnoresDevTokenInDevBuild(t *testing.T) {
	port := freeLoopbackPort(t)
	configPath, _, _ := writeProductionFixture(t, port, defaultProductionFixtureOptions())
	setProductionEnv(t, configPath)
	t.Setenv("TONG_DEV_TOKEN", "development-token-for-tongpanel-only-123456789")
	base, _, stop := startProductionDaemon(t, configPath)
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodGet, base+"/api/v1/me", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer development-token-for-tongpanel-only-123456789")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me with a dev bearer on the production daemon status=%d, want 401", resp.StatusCode)
	}
	if err := stop(); err != nil {
		t.Fatalf("production daemon did not stop cleanly: %v", err)
	}
}
