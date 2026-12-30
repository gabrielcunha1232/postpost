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

type Volume struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type Instance struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	HostPort int    `json:"host_port"`
}

type Schedule struct {
	Every string    `json:"every"`
	Keep  int       `json:"keep"`
	Live  bool      `json:"live,omitempty"`
	Last  time.Time `json:"last,omitempty"`
}

type Release struct {
	Version int       `json:"version"`
	Image   string    `json:"image"`
	Commit  string    `json:"commit"`
	Kind    string    `json:"kind,omitempty"`
	At      time.Time `json:"at"`
}

type App struct {
	Name          string            `json:"name"`
	Repo          string            `json:"repo"`
	Branch        string            `json:"branch,omitempty"`
	Port          int               `json:"port"`
	EnvEnc        string            `json:"env_enc,omitempty"`
	LegacyEnv     map[string]string `json:"env,omitempty"`
	GitAuthEnc    string            `json:"git_auth_enc,omitempty"`
	DeployKeyEnc  string            `json:"deploy_key_enc,omitempty"`
	DeployKeyPub  string            `json:"deploy_key_pub,omitempty"`
	Backup        *Schedule         `json:"backup,omitempty"`
	Replicas      int               `json:"replicas,omitempty"`
	Extra         []Instance        `json:"extra,omitempty"`
	Memory        string            `json:"memory,omitempty"`
	CPUs          string            `json:"cpus,omitempty"`
	Releases      []Release         `json:"releases,omitempty"`
	WebhookEnc    string            `json:"webhook_enc,omitempty"`
	Domains       []string          `json:"domains,omitempty"`
	Volumes       []Volume          `json:"volumes,omitempty"`
	Kind          string            `json:"kind,omitempty"`
	Image         string            `json:"image,omitempty"`
	Commit        string            `json:"commit,omitempty"`
	ContainerID   string            `json:"container_id,omitempty"`
	ContainerName string            `json:"container_name,omitempty"`
	HostPort      int               `json:"host_port,omitempty"`
	Status        string            `json:"status"`
	LastError     string            `json:"last_error,omitempty"`
	DeployedAt    time.Time         `json:"deployed_at,omitempty"`
}

type Store struct {
	mu   sync.Mutex
	path string
	apps map[string]App
}

func Open(path string) (*Store, error) {
	s := &Store{path: path, apps: map[string]App{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.apps); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Get(name string) (App, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.apps[name]
	return a, ok
}

func (s *Store) List() []App {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]App, 0, len(s.apps))
	for _, a := range s.apps {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Store) Put(a App) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apps[a.Name] = a
	return s.save()
}

func (s *Store) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.apps, name)
	return s.save()
}

func (s *Store) save() error {
	b, err := json.MarshalIndent(s.apps, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
