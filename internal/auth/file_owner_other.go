//go:build !linux

package auth

import (
	"errors"
	"os"
)

// fileOwnerUID fails closed off Linux: a production panel config must be
// owned by the panel UID, and ownership cannot be verified here.
func fileOwnerUID(info os.FileInfo) (int, error) {
	return 0, errors.New("file ownership cannot be verified on this platform")
}
