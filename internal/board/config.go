// Package board projects bounded observations without executing work.
package board

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
)

const maxSourceBytes = 4 << 20

var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var shaPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)

// ReadPrivate reads a bounded, owned regular file in a private directory.
func ReadPrivate(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("board: source path must be absolute")
	}
	if err := PrivateDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.New("board: private source unavailable")
	}
	file := os.NewFile(uintptr(fd), "private source")
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || info.Size() > maxSourceBytes {
		return nil, errors.New("board: source must be owned, regular, mode 0600 and bounded")
	}
	return io.ReadAll(io.LimitReader(file, maxSourceBytes+1))
}

// PrivateDirectory verifies an existing owned mode-0700 directory, not a symlink.
func PrivateDirectory(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("board: directory must be absolute")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0700 || st.Uid != uint32(os.Geteuid()) {
		return errors.New("board: directory must be owned and mode 0700")
	}
	return nil
}

// LoadConfig parses strict protobuf JSON and applies bounded defaults.
func LoadConfig(path string) (*factoryv1.BoardConfig, error) {
	data, err := ReadPrivate(path)
	if err != nil {
		return nil, err
	}
	cfg := &factoryv1.BoardConfig{}
	if err := protojson.Unmarshal(data, cfg); err != nil {
		return nil, errors.New("board: invalid private configuration")
	}
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ValidateConfig applies defaults and rejects unsafe observation routes.
func ValidateConfig(c *factoryv1.BoardConfig) error {
	if c.GetListenAddress() == "" {
		c.ListenAddress = "127.0.0.1:8787"
	}
	if c.GetRefreshInterval() == nil {
		c.RefreshInterval = durationpb.New(60 * time.Second)
	}
	if c.GetCollectionInterval() == nil {
		c.CollectionInterval = durationpb.New(300 * time.Second)
	}
	if err := validateIntervals(c); err != nil {
		return err
	}

	if err := validateAddress(c.GetListenAddress()); err != nil {
		return err
	}
	if _, err := time.LoadLocation(c.GetTimeZone()); err != nil || c.GetTimeZone() == "" {
		return errors.New("board: valid timezone required")
	}
	if !filepath.IsAbs(c.GetStateDirectory()) || !filepath.IsAbs(c.GetWorkerSource()) {
		return errors.New("board: absolute private paths required")
	}
	return validateRepositories(c.GetRepositories())
}

func validateAddress(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" || port == "0" {
		return errors.New("board: listener must be 127.0.0.1 and a nonzero port")
	}
	n, err := net.LookupPort("tcp", port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("board: invalid port")
	}
	return nil
}

func validateRepositories(repositories []*factoryv1.BoardRepository) error {
	if len(repositories) == 0 || len(repositories) > 8 {
		return errors.New("board: one to eight repositories required")
	}
	seen := map[string]bool{}
	for _, r := range repositories {
		if !repositoryPattern.MatchString(r.GetRepository()) || seen[r.GetRepository()] {
			return errors.New("board: invalid or duplicate repository")
		}
		seen[r.GetRepository()] = true
		if err := validateRepository(r); err != nil {
			return err
		}
	}
	return nil
}

func validateRepository(r *factoryv1.BoardRepository) error {
	if r.GetMainBranch() == "" || strings.ContainsAny(r.GetMainBranch(), "?#\\\x00") || len(r.GetRequiredChecks()) == 0 {
		return fmt.Errorf("board: main branch and required checks needed")
	}
	for _, check := range r.GetRequiredChecks() {
		if strings.TrimSpace(check) == "" {
			return errors.New("board: empty required check")
		}
	}
	return nil
}

func validateIntervals(c *factoryv1.BoardConfig) error {
	if c.GetRefreshInterval().CheckValid() != nil || c.GetCollectionInterval().CheckValid() != nil {
		return errors.New("board: invalid refresh duration")
	}
	refresh, collect := c.GetRefreshInterval().AsDuration(), c.GetCollectionInterval().AsDuration()
	if refresh < 30*time.Second || refresh > 300*time.Second || collect < 60*time.Second || collect > 3600*time.Second {
		return errors.New("board: invalid refresh bounds")
	}
	if refresh%time.Second != 0 || collect%time.Second != 0 {
		return errors.New("board: refresh intervals must be whole seconds")
	}
	return nil
}
