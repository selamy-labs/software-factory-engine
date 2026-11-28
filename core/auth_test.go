package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAuthTokenIsPrivateAndRotates(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	first, err := createAuthToken(root)
	if err != nil {
		t.Fatal(err)
	}
	// Act
	second, err := createAuthToken(root)
	info, statErr := os.Stat(filepath.Join(root, authFile))
	// Assert
	if err != nil || statErr != nil || len(second) != 64 || first == second || info.Mode().Perm() != 0600 {
		t.Fatalf("error=%v stat=%v info=%v", err, statErr, info)
	}
}

func TestAuthTokenRejectsSharedStateRoot(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := createAuthToken(root)
	// Assert
	if err == nil {
		t.Fatal("shared root accepted")
	}
}

func TestAuthTokenRejectsSymlink(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	target := filepath.Join(privateTestDir(t), "target")
	if err := os.WriteFile(target, []byte("preserved"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, authFile)); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := createAuthToken(root)
	data, readErr := os.ReadFile(target)
	// Assert
	if err == nil || readErr != nil || string(data) != "preserved" {
		t.Fatalf("error=%v read=%v data=%q", err, readErr, data)
	}
}

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAuthTokenRejectsMissingRoot(t *testing.T) {
	// Arrange
	root := filepath.Join(privateTestDir(t), "missing")
	// Act
	_, err := createAuthToken(root)
	// Assert
	if !os.IsNotExist(err) {
		t.Fatalf("err=%v", err)
	}
}

func TestAuthTokenRejectsPublicTokenFile(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	path := filepath.Join(root, authFile)
	if err := os.WriteFile(path, []byte("not secret"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := createAuthToken(root)
	// Assert
	if err == nil {
		t.Fatal("public token accepted")
	}
}
