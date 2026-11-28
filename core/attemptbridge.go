package core

import (
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// AttemptBridge serves the existing signed capabilities over a private Unix
// socket, constrained to one attempt. The caller owns its lifetime.
type AttemptBridge struct {
	listener net.Listener
	server   *http.Server
}

// OpenAttemptBridge binds a socket in an existing private directory. It never
// unlinks an existing path, and leaves the Core TCP listeners unchanged.
func (s *LocalObjects) OpenAttemptBridge(path, item string, epoch int64) (*AttemptBridge, error) {
	handler, err := s.AttemptHandler(item, epoch)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("core: bridge socket path must be absolute and clean")
	}
	info, err := os.Lstat(filepath.Dir(path))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("core: bridge directory must be private")
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return &AttemptBridge{listener: listener, server: &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}}, nil
}

// Serve runs until Close is called or the listener fails.
func (b *AttemptBridge) Serve() error { return b.server.Serve(b.listener) }

// Close terminates the server and removes its Unix socket.
func (b *AttemptBridge) Close() error {
	serverErr := b.server.Close()
	listenerErr := b.listener.Close()
	if errors.Is(listenerErr, net.ErrClosed) {
		listenerErr = nil
	}
	return errors.Join(serverErr, listenerErr)
}
