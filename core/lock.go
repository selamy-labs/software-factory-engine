// Package core owns the local Factory service.
package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrStoreOwned indicates another Core process holds the store root.
var ErrStoreOwned = errors.New("core: store root is already owned")

// LockStoreRoot holds exclusive local ownership until the returned file closes.
// The caller must retain it for the entire lifetime of the service.
func LockStoreRoot(root string) (*os.File, error) {
	if root == "" || !filepath.IsAbs(root) {
		return nil, errors.New("core: store root must be absolute")
	}
	fd, err := syscall.Open(filepath.Join(root, ".factory-core.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("core: open store lock: %w", err)
	}
	file := os.NewFile(uintptr(fd), "store lock")
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrStoreOwned
		}
		return nil, fmt.Errorf("core: lock store: %w", err)
	}
	return file, nil
}
