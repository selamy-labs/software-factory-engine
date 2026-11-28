package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// File stores a bounded snapshot under a directory. Its lock serializes all
// instances using that directory, including instances in other processes.
type File struct {
	root  string
	limit int64
}
type fileObject struct {
	Data       []byte `json:"data,omitempty"`
	Generation int64  `json:"generation"`
	Deleted    bool   `json:"deleted,omitempty"`
}
type fileSnapshot map[string]fileObject

// NewFile opens a bounded local store. The limit includes serialized metadata.
func NewFile(root string, limit int64) (*File, error) {
	if limit <= 0 {
		return nil, errors.New("store: file limit must be positive")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	return &File{root: root, limit: limit}, nil
}

func (f *File) locked(ctx context.Context, fn func(fileSnapshot) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(f.root, ".store.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if err = ctx.Err(); err != nil {
		return err
	}
	snapshot, err := f.read()
	if err != nil {
		return err
	}
	changed, err := fn(snapshot)
	if err != nil || !changed {
		return err
	}
	return f.write(snapshot)
}
func (f *File) read() (fileSnapshot, error) {
	path := filepath.Join(f.root, "objects.json")
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileSnapshot{}, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Size() > f.limit {
		return nil, errors.New("store: snapshot exceeds limit")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var snapshot fileSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("store: decode snapshot: %w", err)
	}
	if snapshot == nil {
		return nil, errors.New("store: invalid snapshot")
	}
	return snapshot, nil
}
func (f *File) write(snapshot fileSnapshot) error {
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if int64(len(data)) > f.limit {
		return errors.New("store: snapshot exceeds limit")
	}
	tempPath := filepath.Join(f.root, ".snapshot.tmp")
	if err := os.Remove(tempPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = writeSnapshotFile(tmp, data); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(f.root, "objects.json")); err != nil {
		return err
	}
	dir, err := os.Open(f.root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func writeSnapshotFile(tmp *os.File, data []byte) error {
	_, err := tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Get implements Store.
func (f *File) Get(ctx context.Context, name string) ([]byte, int64, error) {
	var obj fileObject
	err := f.locked(ctx, func(s fileSnapshot) (bool, error) {
		var ok bool
		obj, ok = s[name]
		if !ok || obj.Deleted {
			return false, ErrNotFound
		}
		return false, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return obj.Data, obj.Generation, nil
}

// GetGeneration implements Store.
func (f *File) GetGeneration(ctx context.Context, name string, generation int64) ([]byte, error) {
	if generation <= 0 {
		return nil, ErrInvalidGeneration
	}
	data, actual, err := f.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	if actual != generation {
		return nil, ErrNotFound
	}
	return data, nil
}

// Put implements Store.
func (f *File) Put(ctx context.Context, name string, data []byte, expected int64) (int64, error) {
	if int64(len(data)) > f.limit || int64(len(name)) > f.limit {
		return 0, errors.New("store: object exceeds limit")
	}
	var next int64
	err := f.locked(ctx, func(s fileSnapshot) (bool, error) {
		obj := s[name]
		current := obj.Generation
		if obj.Deleted {
			current = 0
		}
		if current != expected {
			return false, &PreconditionError{Name: name, Expected: expected, Actual: current}
		}
		if obj.Generation == int64(^uint64(0)>>1) {
			return false, errors.New("store: generation exhausted")
		}
		next = obj.Generation + 1
		s[name] = fileObject{Data: data, Generation: next}
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	return next, nil
}

// Delete implements Store.
func (f *File) Delete(ctx context.Context, name string, expected int64) error {
	return f.locked(ctx, func(s fileSnapshot) (bool, error) {
		obj, ok := s[name]
		if !ok || obj.Deleted {
			return false, ErrNotFound
		}
		if expected != 0 && expected != obj.Generation {
			return false, &PreconditionError{Name: name, Expected: expected, Actual: obj.Generation}
		}
		obj.Data = nil
		obj.Deleted = true
		s[name] = obj
		return true, nil
	})
}

// List implements Store.
func (f *File) List(ctx context.Context, prefix string) ([]string, error) {
	names := []string{}
	err := f.locked(ctx, func(s fileSnapshot) (bool, error) {
		for name, obj := range s {
			if !obj.Deleted && strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
		return false, nil
	})
	sort.Strings(names)
	return names, err
}
