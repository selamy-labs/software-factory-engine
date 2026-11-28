package core

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/store"
)

// LocalObjects serves time-limited, method-bound object capabilities on a
// loopback listener. A restart invalidates URLs issued by the old process.
type LocalObjects struct {
	listener net.Listener
	store    store.Store
	key      [32]byte
	base     string
	maxBytes int64
	now      func() time.Time
}

// NewLocalObjects creates a signer and handler for an already bound listener.
func NewLocalObjects(listener net.Listener, objects store.Store, maxBytes int64) (*LocalObjects, error) {
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !address.IP.IsLoopback() || objects == nil || maxBytes <= 0 {
		return nil, errors.New("core: local objects require a loopback listener, store and positive limit")
	}
	server := &LocalObjects{listener: listener, store: objects, base: "http://" + listener.Addr().String(), maxBytes: maxBytes, now: time.Now}
	if _, err := rand.Read(server.key[:]); err != nil {
		return nil, err
	}
	return server, nil
}

// Run serves capabilities on the listener validated by NewLocalObjects.
// Cancellation stops the server and closes its active connections.
func (s *LocalObjects) Run(ctx context.Context) error {
	server := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second}
	finished := make(chan error, 1)
	go func() { finished <- server.Serve(s.listener) }()
	select {
	case err := <-finished:
		return err
	case <-ctx.Done():
		if err := server.Close(); err != nil {
			return err
		}
		<-finished
		return ctx.Err()
	}
}

func (s *LocalObjects) signature(method, encoded, expiry string) string {
	mac := hmac.New(sha256.New, s.key[:])
	_, _ = fmt.Fprintf(mac, "%s\n%s\n%s", method, encoded, expiry)
	return hex.EncodeToString(mac.Sum(nil))
}

// SignedURL implements credentials.Signer.
func (s *LocalObjects) SignedURL(object, method string, expiry time.Time) (string, error) {
	if object == "" || (method != http.MethodGet && method != http.MethodPut) || !expiry.After(s.now()) {
		return "", errors.New("core: invalid object capability")
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte(object))
	expires := strconv.FormatInt(expiry.Unix(), 10)
	query := url.Values{"method": {method}, "expires": {expires}, "signature": {s.signature(method, encoded, expires)}}
	return s.base + "/objects/" + encoded + "?" + query.Encode(), nil
}

// AttemptHandler limits a transport to one attempt even if another attempt's
// otherwise valid capability is presented. ServeHTTP still checks the signed
// method, object and expiry.
func (s *LocalObjects) AttemptHandler(item string, epoch int64) (http.Handler, error) {
	if s == nil || !itemName.MatchString("items/"+item) || epoch <= 0 {
		return nil, errors.New("core: invalid attempt scope")
	}
	prefix := credentials.AttemptPrefix(item, epoch)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encoded := strings.TrimPrefix(r.URL.Path, "/objects/")
		name, err := base64.RawURLEncoding.DecodeString(encoded)
		if encoded == r.URL.Path || err != nil || !strings.HasPrefix(string(name), prefix) {
			http.Error(w, "object outside attempt scope", http.StatusForbidden)
			return
		}
		s.ServeHTTP(w, r)
	}), nil
}

// ServeHTTP enforces the signed capability before accessing its one object.
func (s *LocalObjects) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	encoded := strings.TrimPrefix(r.URL.Path, "/objects/")
	if encoded == r.URL.Path || encoded == "" || strings.Contains(encoded, "/") {
		http.NotFound(w, r)
		return
	}
	query := r.URL.Query()
	expires := query.Get("expires")
	deadline, err := strconv.ParseInt(expires, 10, 64)
	provided, decodeErr := hex.DecodeString(query.Get("signature"))
	expected, _ := hex.DecodeString(s.signature(r.Method, encoded, expires))
	if err != nil || decodeErr != nil || query.Get("method") != r.Method || !hmac.Equal(provided, expected) || !s.now().Before(time.Unix(deadline, 0)) {
		http.Error(w, "invalid or expired capability", http.StatusForbidden)
		return
	}
	name, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(name) == 0 {
		http.Error(w, "invalid object name", http.StatusBadRequest)
		return
	}
	s.serveObject(w, r, string(name))
}

func (s *LocalObjects) serveObject(w http.ResponseWriter, r *http.Request, name string) {
	switch r.Method {
	case http.MethodGet:
		s.getObject(w, r, name)
	case http.MethodPut:
		s.putObject(w, r, name)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *LocalObjects) getObject(w http.ResponseWriter, r *http.Request, name string) {
	data, _, err := s.store.Get(r.Context(), name)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil || int64(len(data)) > s.maxBytes {
		http.Error(w, "object unavailable", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(data)
}

func (s *LocalObjects) putObject(w http.ResponseWriter, r *http.Request, name string) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBytes))
	if err != nil {
		http.Error(w, "upload exceeds limit or cannot be read", http.StatusRequestEntityTooLarge)
		return
	}
	_, generation, err := s.store.Get(r.Context(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		http.Error(w, "object unavailable", http.StatusInternalServerError)
		return
	}
	if _, err = s.store.Put(r.Context(), name, data, generation); err != nil {
		http.Error(w, "object write failed", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusOK)
}
