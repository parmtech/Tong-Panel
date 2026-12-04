//go:build !tongdev

// Production build of the dev-token loader.
//
// This file is compiled in every default build (CI, release, any
// shipped binary). It is the D2 gate (TP3 verification of the TP6
// auth surface, 2026-12-04): before this change, running the shipped
// tongd binary with TONG_DEV_TOKEN set minted a bearer token
// authenticating as an Owner, gated by nothing but an environment
// variable. Now the default build cannot enable dev tokens at all:
// a set TONG_DEV_TOKEN fails startup fast, with a clear error, before
// any state is opened or any listener is bound. The -tags tongdev
// build (dev_token.go) is the only build that can load a dev token,
// and it must be chosen explicitly at build time.
//
// The gate is deliberately fail-fast rather than silently ignoring
// the variable: silently ignoring it would let an operator believe
// dev authentication was on when it was not, and would hide a
// misconfigured deployment.

package main

import (
	"errors"
	"os"

	"github.com/parmtech/tong-panel/internal/auth"
)

var errDevTokenUnavailableInBuild = errors.New("dev tokens are not available in this build; rebuild with -tags tongdev for local development")

// loadDevTokenKeys always returns nil keys in a production build. A
// set TONG_DEV_TOKEN is an error, not a silent no-op.
func loadDevTokenKeys() (*auth.Store, error) {
	if os.Getenv("TONG_DEV_TOKEN") != "" {
		return nil, errDevTokenUnavailableInBuild
	}
	return nil, nil
}
