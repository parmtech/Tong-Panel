package installer

import (
	"path/filepath"
)

// Install paths, all joined under Options.Root ("/" in production, a temp
// dir in tests). The journal and preflight-report paths are fixed by the
// design (§4.2, §4.3) and must never be pointed anywhere else.
const (
	// JournalPath is the install journal (design §4.3). Opened at Stage 3,
	// durable on disk, never /tmp.
	JournalPath = "var/lib/tong-panel/installer/journal.sqlite"
	// PreflightReportPath is the standalone preflight report (design §4.2).
	// It is a separate file, not the journal; the journal records its hash
	// and path at Stage 3.
	PreflightReportPath = "var/lib/tong-panel/installer/preflight-report.json"
	// BootstrapFile is the first-login handoff (design §4.6): the bootstrap
	// secret's hash, expiry and admin username for the panel's first-login
	// flow (TP6). The secret value itself is never written anywhere.
	BootstrapFile = "var/lib/tong-panel/installer/bootstrap.json"
	// PanelDBPath is the panel metadata database.
	PanelDBPath = "var/lib/tong-panel/panel.db"
	// PanelDataTree is the panel's data directory (design §4.4). The .deb
	// owns this tree and its postinst creates it (TP2 round 10, Q3); the
	// installer writes into it as root and chowns files to the panel UID.
	// If the tree is missing the installer fails closed with a named error
	// instead of creating it silently — a missing tree is a packaging
	// failure, not something to paper over at install time.
	PanelDataTree = "var/lib/tong-panel"
	// PanelServiceUser is the service user (TP2 round 10, Q2): created by
	// the .deb postinst, NOT by the installer. The panel daemon runs as
	// this user and owns the panel database; the installer chowns the DB
	// and the bootstrap handoff to it at Stage 6.
	PanelServiceUser = "tong-panel"
	// PanelConfigDir is the panel's configuration directory (TP2 round 10,
	// Q1: /etc/tong-panel/panel.conf + a separate auth-secrets file). The
	// .deb postinst creates it (0700, panel UID) alongside the data tree
	// (TP2 round 16, comment 7404273990); the installer fails closed if
	// it is missing, and never creates it. `tongctl setup` (TP6) writes
	// the initial panel.conf + auth-secrets into it, after the installer
	// run and before the first daemon start.
	PanelConfigDir = "etc/tong-panel"
	// PanelConfigFile is the panel's configuration file (TP2 round 10,
	// Q1: strict key = value). The systemd drop-in sets
	// TONG_PANEL_CONFIG to this path (TP2 round 16); the daemon errors
	// fail-closed if it is absent, and the error names `tongctl setup`.
	// Stage 7 treats its existence as "setup has run" (see runHealth).
	PanelConfigFile = "etc/tong-panel/panel.conf"
	// PanelConfigEnvVar is the environment variable the drop-in sets to
	// point the daemon at its configuration file (TP2 round 16).
	PanelConfigEnvVar = "TONG_PANEL_CONFIG"
	// TLSDir holds the panel's own hostname certificate (design §4.5).
	TLSDir      = "etc/tong-panel/tls"
	TLSCertFile = "etc/tong-panel/tls/fullchain.pem"
	TLSKeyFile  = "etc/tong-panel/tls/privkey.pem"
	// AgentSocketDir is the privileged agent socket's parent directory
	// (internal/agent requires a private directory owned by the running user).
	AgentSocketDir  = "run/tong-panel"
	AgentSocketPath = "run/tong-panel/agent.sock"
	// ProductionServiceName is the panel service the installer starts at
	// Stage 7 (D-C design,
	// hidden_files/tp4-daemon-start-path-design-2026-12-04.md §3). The
	// name follows the release package name (tong-panel, not
	// tong-panel-dev) and is RECOMMENDED, pending TP2 confirmation as
	// part of D-C: if TP2 confirms a different name it is a one-line
	// change here. The installer starts ONLY this unit, never the dev
	// unit — the dev service (tong-panel-dev.service) belongs to the
	// dev package for manual dev use and is out of the installer's
	// scope. Its maintainer scripts must never enable or start the
	// production unit (design §4.4).
	ProductionServiceName = "tong-panel.service"
	// ProductionServiceUnitFile is the production service unit as
	// installed by the release package. Stage 7 treats its presence as
	// the signal that the production daemon runtime exists (D-C design
	// §5, second gate): the release package installs the unit, so a
	// missing unit file means the runtime is not installed — the
	// installer defers the daemon half instead of starting the dev
	// service as a substitute. The unit file itself belongs to the
	// release package (tong-panel), which does not exist yet as a
	// separate build; it is NOT created by this branch.
	ProductionServiceUnitFile = "etc/systemd/system/tong-panel.service"
	// ProductionServiceDropIn is the installer-managed systemd drop-in
	// (Stage 4) for the production service: it points the daemon at
	// its configuration file (TP2 round 16).
	ProductionServiceDropInDir  = "etc/systemd/system/tong-panel.service.d"
	ProductionServiceDropInFile = "etc/systemd/system/tong-panel.service.d/installer.conf"
	// NginxPanelVhost is the panel's own TLS reverse-proxy vhost (Stage 4).
	// This is the panel front-end, not a tenant site vhost
	// (internal/sites renders tenant site vhosts; it is not reused here).
	NginxPanelVhostAvailable = "etc/nginx/sites-available/tong-panel"
	NginxPanelVhostEnabled   = "etc/nginx/sites-enabled/tong-panel"
	// PanelDBEnvVar is the environment variable the dev daemon reads for
	// its SQLite path (cmd/tongd, TONG_DEV_SQLITE_DB). The installer
	// does NOT set it anywhere: the production drop-in carries
	// TONG_PANEL_CONFIG only (TP6 §5.2 — secrets travel in files,
	// never in env; the daemon reads its DB path from panel.conf).
	// The constant is kept for the dev daemon's own documentation
	// and for tests of the dev path; no installer code sets it.
	PanelDBEnvVar = "TONG_DEV_SQLITE_DB"
	// PanelListenAddr is tongd's loopback listen address (cmd/tongd).
	PanelListenAddr = "127.0.0.1:8090"
)

// join joins a path under the install root.
func join(root, rel string) string {
	return filepath.Join(root, rel)
}

// InstallerDirMode is the mode for installer-owned directories (root only).
const InstallerDirMode = 0o700

// SecretFileMode is the mode for files holding secret material or hashes
// of it (journal, bootstrap handoff, TLS private key, panel database).
const SecretFileMode = 0o600
