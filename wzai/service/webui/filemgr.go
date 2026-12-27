package webui

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// FileEntry describes a managed file (uploads, downloads, generated assets).
type FileEntry struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	Mime    string    `json:"mime,omitempty"`
	Owner   string    `json:"owner,omitempty"` // plugin name or "core"
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires,omitempty"` // zero = permanent
}

// FileManager tracks files created/consumed by plugins (uploads, temp files).
type FileManager struct {
	mu    sync.RWMutex
	files map[string]*FileEntry
}

func NewFileManager() *FileManager {
	return &FileManager{files: map[string]*FileEntry{}}
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Register records a file under management.
func (m *FileManager) Register(path string, size int64, mime, owner string, ttl time.Duration) *FileEntry {
	e := &FileEntry{
		ID: newID(), Path: path, Size: size, Mime: mime, Owner: owner,
		Created: time.Now(),
	}
	if ttl > 0 {
		e.Expires = e.Created.Add(ttl)
	}
	m.mu.Lock()
	m.files[e.ID] = e
	m.mu.Unlock()
	return e
}

// Get fetches an entry by ID.
func (m *FileManager) Get(id string) (*FileEntry, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.files[id]
	if ok && !e.Expires.IsZero() && time.Now().After(e.Expires) {
		return nil, false
	}
	return e, ok
}

// List returns all live entries.
func (m *FileManager) List() []*FileEntry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*FileEntry, 0, len(m.files))
	now := time.Now()
	for _, e := range m.files {
		if !e.Expires.IsZero() && now.After(e.Expires) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// Remove deletes an entry.
func (m *FileManager) Remove(id string) {
	m.mu.Lock()
	delete(m.files, id)
	m.mu.Unlock()
}
