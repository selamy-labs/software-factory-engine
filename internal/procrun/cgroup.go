package procrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// TerminateAndRemoveCgroup terminates and removes an owned cgroup v2 subtree.
// The caller must establish ownership of cgDir before calling it.
func TerminateAndRemoveCgroup(ctx context.Context, cgDir string) error {
	return terminateAndRemoveCgroup(ctx, cgDir, checkCgroup2Filesystem, os.Remove)
}

func checkCgroup2Filesystem(cgDir string) error {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(cgDir, &fs); err != nil {
		return err
	}
	if uint64(fs.Type) != 0x63677270 {
		return errors.New("procrun: path is not on cgroup v2")
	}
	return nil
}

func terminateAndRemoveCgroup(ctx context.Context, cgDir string, verify func(string) error, remove func(string) error) error {
	if err := validateCgroupPath(cgDir, verify); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		done, err := terminateCgroupPass(cgDir, remove)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("procrun: cgroup not empty: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func terminateCgroupPass(cgDir string, remove func(string) error) (bool, error) {
	dirs, err := cgroupDirs(cgDir)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if err := killCgroupDirs(dirs); err != nil {
		return false, err
	}
	empty, err := cgroupEmpty(dirs)
	if err != nil || !empty {
		return false, err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := remove(dirs[i]); err != nil {
			return false, err
		}
	}
	return true, nil
}

func validateCgroupPath(cgDir string, verify func(string) error) error {
	if cgDir == "" || !filepath.IsAbs(cgDir) || filepath.Clean(cgDir) != cgDir || cgDir == "/" {
		return errors.New("procrun: invalid cgroup path")
	}
	resolved, err := filepath.EvalSymlinks(cgDir)
	if err != nil {
		return err
	}
	if resolved != cgDir {
		return errors.New("procrun: symlinked cgroup path")
	}
	return verify(cgDir)
}

func killCgroupDirs(dirs []string) error {
	for _, dir := range dirs {
		kill := filepath.Join(dir, "cgroup.kill")
		err := os.WriteFile(kill, []byte("1\n"), 0)
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			return err
		}
		// A numeric PID can be reused between reading cgroup.procs and kill.
		// Without cgroup.kill, retain the subtree instead of risking an
		// unrelated process; recovery will quarantine the attempt.
		if strings.TrimSpace(string(data)) != "" {
			return errors.New("procrun: cgroup.kill unavailable for populated cgroup")
		}
	}
	return nil
}

func cgroupDirs(root string) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("procrun: symlink in cgroup subtree")
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	return dirs, err
}

func cgroupEmpty(dirs []string) (bool, error) {
	for _, dir := range dirs {
		data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(string(data)) != "" {
			return false, nil
		}
		empty, err := cgroupEventsEmpty(dir)
		if err != nil || !empty {
			return empty, err
		}
	}
	return true, nil
}

func cgroupEventsEmpty(dir string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "populated" {
			return fields[1] == "0", nil
		}
	}
	return false, errors.New("procrun: missing populated event")
}
