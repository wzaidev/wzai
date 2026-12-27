package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Store is a small JSON-file-backed KV store (lowdb equivalent).
type Store struct {
	mu       sync.Mutex
	path     string
	Data     map[string]any
	compress bool
}

func NewStore(path string, defaults map[string]any) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	s := &Store{path: path, Data: map[string]any{}}
	for k, v := range defaults {
		s.Data[k] = v
	}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil && len(raw) > 0:
		var onDisk map[string]any
		// 损坏的 JSON 必须报错：静默忽略会在下一次写入时覆盖掉用户数据。
		if err := json.Unmarshal(raw, &onDisk); err != nil {
			return nil, fmt.Errorf("store parse %s: %w", path, err)
		}
		for k, v := range onDisk {
			s.Data[k] = v
		}
	case err != nil && !os.IsNotExist(err):
		// 读取失败（权限/占用等）同样不能被静默吞掉。
		return nil, fmt.Errorf("store read %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) Get(key string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Data[key]
}

func (s *Store) Set(key string, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Data[key] = v
	return s.saveLocked()
}

// Update reads-modifies-writes atomically.
func (s *Store) Update(fn func(data map[string]any)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s.Data)
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.Data, "", "  ")
	if err != nil {
		return fmt.Errorf("store save: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) Path() string { return s.path }
