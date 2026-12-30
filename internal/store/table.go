package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type Link struct {
	App string `json:"app"`
	Var string `json:"var"`
}

type DB struct {
	Name          string    `json:"name"`
	Engine        string    `json:"engine"`
	Image         string    `json:"image"`
	ContainerID   string    `json:"container_id"`
	ContainerName string    `json:"container_name"`
	Volume        string    `json:"volume"`
	PasswordEnc   string    `json:"password_enc"`
	HostPort      int       `json:"host_port"`
	Public        bool      `json:"public,omitempty"`
	Links         []Link    `json:"links,omitempty"`
	Backup        *Schedule `json:"backup,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

type Table[T any] struct {
	mu    sync.Mutex
	path  string
	items map[string]T
}

func OpenTable[T any](path string) (*Table[T], error) {
	t := &Table[T]{path: path, items: map[string]T{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &t.items); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *Table[T]) Get(key string) (T, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.items[key]
	return v, ok
}

func (t *Table[T]) List() []T {
	t.mu.Lock()
	defer t.mu.Unlock()
	keys := make([]string, 0, len(t.items))
	for k := range t.items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]T, 0, len(keys))
	for _, k := range keys {
		out = append(out, t.items[k])
	}
	return out
}

func (t *Table[T]) Put(key string, v T) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.items[key] = v
	return t.save()
}

func (t *Table[T]) Delete(key string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.items, key)
	return t.save()
}

func (t *Table[T]) save() error {
	b, err := json.MarshalIndent(t.items, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return err
	}
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, t.path)
}
