//go:build tongdev

// Development-only build of the dev-token loader.
//
// This file is compiled ONLY when the binary is built with
// "-tags tongdev". A default build (what CI and any shipped binary
// use) compiles dev_token_production.go instead, which refuses
// TONG_DEV_TOKEN outright — so a production build can never be turned
// into an Owner-authenticating server by setting an environment
// variable.
//
// The build tag is applied here, at the daemon boundary, and not on
// internal/auth/devtokens.go: auth.NewDevStore is test infrastructure
// used by internal/api tests in the default build, and the Store
// holds only what its caller puts in. With no caller in a default
// build, no dev token can authenticate anyone.

package main

import (
	"errors"
	"os"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/rbac"
)

// loadDevTokenKeys reads TONG_DEV_TOKEN and, when set, builds the
// development-only bearer store that authenticates as the local-dev
// Owner. Empty means no dev authentication (same as before). Any
// NewDevStore failure is reported without the token value.
func loadDevTokenKeys() (*auth.Store, error) {
	token := os.Getenv("TONG_DEV_TOKEN")
	if token == "" {
		return nil, nil
	}
	keys, err := auth.NewDevStore(map[string]rbac.Principal{token: {UserID: "local-dev", TenantID: "dev-tenant", Role: rbac.Owner}})
	if err != nil {
		return nil, errors.New("invalid TONG_DEV_TOKEN; expected random token >= 32 characters")
	}
	return keys, nil
}
