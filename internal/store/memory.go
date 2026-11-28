package store

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

// Memory is the in-memory Store. It is the fake every unit test uses and is
// safe for concurrent use. Generations are a per-name counter that survives
// deletion, so a re-created name continues from where it left off.
type Memory struct {
	mu      sync.Mutex
	objects map[string]memoryObject
	last    map[string]int64 // highest generation ever issued per name
}

type memoryObject struct {
	data       []byte
	generation int64
}

// NewMemory returns an empty Memory.
func NewMemory() *Memory {
	return &Memory{objects: map[string]memoryObject{}, last: map[string]int64{}}
}

// Get implements Store.
func (m *Memory) Get(_ context.Context, name string) ([]byte, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[name]
	if !ok {
		return nil, 0, ErrNotFound
	}
	return append([]byte(nil), obj.data...), obj.generation, nil
}

// GetGeneration implements Store.
func (m *Memory) GetGeneration(_ context.Context, name string, generation int64) ([]byte, error) {
	if generation <= 0 {
		return nil, ErrInvalidGeneration
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[name]
	if !ok || obj.generation != generation {
		return nil, ErrNotFound
	}
	return append([]byte(nil), obj.data...), nil
}

// Put implements Store.
func (m *Memory) Put(_ context.Context, name string, data []byte, ifGeneration int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.objects[name].generation
	if current != ifGeneration {
		return 0, &PreconditionError{Name: name, Expected: ifGeneration, Actual: current}
	}
	next := m.last[name] + 1
	m.last[name] = next
	m.objects[name] = memoryObject{data: append([]byte(nil), data...), generation: next}
	return next, nil
}

// PutFrom implements Streamer by reading r whole, then Put.
func (m *Memory) PutFrom(ctx context.Context, name string, r io.Reader, ifGeneration int64) (int64, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return 0, fmt.Errorf("store: read %s: %w", name, err)
	}
	return m.Put(ctx, name, data, ifGeneration)
}

// Delete implements Store.
func (m *Memory) Delete(_ context.Context, name string, ifGeneration int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[name]
	if !ok {
		return ErrNotFound
	}
	if ifGeneration != 0 && obj.generation != ifGeneration {
		return &PreconditionError{Name: name, Expected: ifGeneration, Actual: obj.generation}
	}
	delete(m.objects, name)
	return nil
}

// List implements Store.
func (m *Memory) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := []string{}
	for name := range m.objects {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}
