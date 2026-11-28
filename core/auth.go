package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const authFile = "core.token"

// createAuthToken rotates the local bearer capability while holding the root lock.
// The root and token must be private to the account running Core.
func createAuthToken(root string) (string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !privateRoot(info) {
		return "", fmt.Errorf("core: state root must be owned and private (mode %s, stat %v, effective UID %d)", info.Mode(), info.Sys(), os.Geteuid())
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	value := hex.EncodeToString(secret[:])
	fd, err := syscall.Open(filepath.Join(root, authFile), syscall.O_WRONLY|syscall.O_CREAT|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), authFile)
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		return "", errors.New("core: token file must be owned and private")
	}
	if err := file.Truncate(0); err != nil {
		return "", err
	}
	if _, err := fmt.Fprint(file, value); err != nil {
		return "", err
	}
	if err := file.Sync(); err != nil {
		return "", err
	}
	return value, nil
}

func privateRoot(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && info.Mode()&os.ModeSymlink == 0 && info.Mode().Perm()&0077 == 0 && st.Uid == uint32(os.Geteuid())
}

func requireToken(token string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, ok := metadata.FromIncomingContext(ctx)
		values := md.Get("authorization")
		if !ok || !validOperatorToken(token, values) {
			return nil, status.Error(codes.Unauthenticated, "local authorization required")
		}
		return handler(ctx, req)
	}
}

func validOperatorToken(token string, values []string) bool {
	return token != "" && len(values) == 1 && subtle.ConstantTimeCompare([]byte(values[0]), []byte("Bearer "+token)) == 1
}
