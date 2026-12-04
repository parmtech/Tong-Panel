//go:build linux

package main

import (
	"errors"
	"os"
	"syscall"
)

func requireBootstrapPlatform() error { return nil }

func requireSecureOwner(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) {
		return errors.New("database and parent must be owned by the local operator")
	}
	return nil
}

// requireOwnedByUID checks a file is owned by the given UID (the panel
// UID for setup files, which is not the operator's own UID when the
// command runs as root).
func requireOwnedByUID(info os.FileInfo, uid int) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != uid {
		return errors.New("panel config and parent must be owned by the panel user")
	}
	return nil
}

// fileOwnerUID returns the owning UID of a file.
func fileOwnerUID(info os.FileInfo) (int, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("file ownership cannot be determined")
	}
	return int(stat.Uid), nil
}
