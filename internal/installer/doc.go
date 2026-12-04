// Package installer implements the Tong Panel one-command installer
// (tongctl install) from the installer design
// (workspace/goals/tong-panel-completion/files/Tong-Panel-Installer-Design.md)
// and docs/INSTALLER_SPEC.md.
//
// The install chain has seven stages: signed immutable release (verify),
// preflight, preview + explicit consent, journaled mutations, TLS bootstrap,
// admin bootstrap + MFA, and health check. A stage that fails stops the
// install; the failure contract in the design (§6) decides resume vs
// rollback vs clean removal.
//
// This package is the first implementation of that chain. It is honest
// about what it does not yet do, and it never claims success for a deferred
// part. The parts that depend on components that do not exist yet in the
// PR branch are recorded in the install report as NOT VERIFIED, not passed:
//
//   - ACME certificate issuance: the branch has ACME preflight checks
//     (internal/sites, internal/api) but no issuance client. Stage 5
//     generates the temporary self-signed panel certificate and records
//     ACME retry as a post-install task.
//   - Privileged host-agent daemon: internal/agent is a library (socket
//     protocol experiment); no daemon binary serves it yet. Stage 4 creates
//     the socket directory and Stage 7 records the agent check as deferred.
//   - First-login bootstrap-secret flow: the installer creates the admin
//     identity (auth.BootstrapOwner) and writes the bootstrap handoff file
//     the panel's first-login flow consumes. That flow is TP6's auth
//     surface (branch tong-panel/adr-accepted-auth-agent); the installer
//     does not duplicate it. The handoff contract is in bootstrap.go.
//
// Build state: unsigned. Signing comes later under ADR-008 custody; until
// then Stage 1 refuses an unsigned release unless --dev-unsigned is given
// interactively, which is journaled as a development install and is never
// allowed in unattended mode.
package installer
