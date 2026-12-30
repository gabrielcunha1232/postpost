package users

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"minipaas/internal/store"
)

const (
	Viewer   = "viewer"
	Deployer = "deployer"
	Admin    = "admin"
)

var (
	ErrNotFound = errors.New("usuário não encontrado")
	nameRe      = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,31}$`)
	ranks       = map[string]int{Viewer: 1, Deployer: 2, Admin: 3}
)

func Rank(role string) int { return ranks[role] }

type User struct {
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	TokenHash string    `json:"token_hash,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type Manager struct {
	Store *store.Table[User]
	mu    sync.Mutex
}

func hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (m *Manager) admins(except string) int {
	n := 0
	for _, u := range m.Store.List() {
		if u.Role == Admin && u.Name != except {
			n++
		}
	}
	return n
}

func (m *Manager) Any() bool { return len(m.Store.List()) > 0 }

func (m *Manager) List() []User {
	list := m.Store.List()
	for i := range list {
		list[i].TokenHash = ""
	}
	return list
}

func (m *Manager) Add(name, role string, hasRoot bool) (string, error) {
	if !nameRe.MatchString(name) {
		return "", fmt.Errorf("nome de usuário inválido %q: use letras minúsculas, dígitos, ponto, hífen ou sublinhado (máx. 32)", name)
	}
	if Rank(role) == 0 {
		return "", fmt.Errorf("papel inválido %q: use viewer, deployer ou admin", role)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if role != Admin && !hasRoot && m.admins(name) == 0 {
		return "", errors.New("crie primeiro um usuário admin (ou defina MINIPAAS_TOKEN no servidor): sem isso ninguém mais conseguiria administrar")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := "mp_" + hex.EncodeToString(raw)
	created := time.Now()
	if prev, ok := m.Store.Get(name); ok {
		created = prev.CreatedAt
	}
	return token, m.Store.Put(name, User{Name: name, Role: role, TokenHash: hash(token), CreatedAt: created})
}

func (m *Manager) Remove(name string, hasRoot bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.Store.Get(name)
	if !ok {
		return ErrNotFound
	}
	if u.Role == Admin && !hasRoot && m.admins(name) == 0 && len(m.Store.List()) > 1 {
		return errors.New("este é o último admin: remova antes os outros usuários, crie outro admin ou defina MINIPAAS_TOKEN")
	}
	return m.Store.Delete(name)
}

func (m *Manager) Find(token string) (User, bool) {
	if token == "" {
		return User{}, false
	}
	want := []byte(hash(token))
	var found User
	ok := false
	for _, u := range m.Store.List() {
		if subtle.ConstantTimeCompare(want, []byte(u.TokenHash)) == 1 {
			found, ok = u, true
		}
	}
	return found, ok
}
