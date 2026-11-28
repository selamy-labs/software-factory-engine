package main

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

// Cross-UID read refusal is the kernel's discretionary access control, not
// launcher logic: the launcher has no UID handling, and every file it
// touches is a constant leaf under its attempt root, whose one
// request-derived segment is `ItemID(item)-epoch` from the controller's
// digest-pinned job request (launcher.go), never from the issue or the
// agent.
// An unprivileged test cannot create a file owned by another UID, so this
// case runs only when the operator prepares one: FACTORY_CUSTODY_OTHER_FILE
// names a regular file owned by a different UID with mode 0600. Without it
// the test skips, and the evidence says so; a 0o000-mode file owned by the
// caller would prove only mode bits, not cross-UID denial.
func TestFileOwnedByAnotherUIDIsNotReadable(t *testing.T) {
	// Arrange
	path := os.Getenv("FACTORY_CUSTODY_OTHER_FILE")
	if path == "" {
		t.Skip("set FACTORY_CUSTODY_OTHER_FILE to a 0600 file owned by another UID; the launcher has no UID logic of its own")
	}
	if os.Getuid() == 0 {
		t.Skip("root bypasses discretionary access control; run unprivileged")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s: no Stat_t", path)
	}
	if !info.Mode().IsRegular() || int(st.Uid) == os.Getuid() || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s must be a 0600 file owned by another UID (uid %d, mode %o)", path, st.Uid, info.Mode().Perm())
	}

	// Act
	_, readErr := os.ReadFile(path)

	// Assert
	if !errors.Is(readErr, os.ErrPermission) {
		t.Fatalf("read of another UID's 0600 file: %v; want permission denied", readErr)
	}
}
