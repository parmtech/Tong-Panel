//go:build linux

package auth

import (
	"errors"
	"os"
	"syscall"
)

// fileOwnerUID returns the owning UID of a file, from the stat result of
// an already-open descriptor or an os.Stat call.
func fileOwnerUID(info os.FileInfo) (int, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("file ownership cannot be determined")
	}
	return int(stat.Uid), nil
}
