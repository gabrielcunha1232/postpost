package secrets

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyFileRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "master.key")
	key, created, err := LoadOrCreateKey(path)
	if err != nil || !created {
		t.Fatalf("criar: created=%v err=%v", created, err)
	}
	again, created, err := LoadOrCreateKey(path)
	if err != nil || created || string(again) != string(key) {
		t.Fatalf("reler: created=%v err=%v igual=%v", created, err, string(again) == string(key))
	}

	var b Box
	if !b.Locked() {
		t.Fatal("Box nova deveria estar travada")
	}
	if _, err := b.Seal("app", map[string]string{"A": "1"}); !errors.Is(err, ErrLocked) {
		t.Fatalf("Seal travado: %v", err)
	}
	if err := b.SetKey(key); err != nil {
		t.Fatal(err)
	}

	sealed, err := b.Seal("app", map[string]string{"JWT_SECRET": "super-secreto"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "super-secreto") {
		t.Fatal("o valor aparece em claro no texto cifrado")
	}
	env, err := b.Open("app", sealed)
	if err != nil || env["JWT_SECRET"] != "super-secreto" {
		t.Fatalf("Open: %v %v", env, err)
	}

	if _, err := b.Open("outro", sealed); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("outro app: %v", err)
	}

	var other Box
	other.SetKey(make([]byte, keySize))
	if _, err := other.Open("app", sealed); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("outra chave: %v", err)
	}

	if s, err := b.Seal("app", nil); s != "" || err != nil {
		t.Fatalf("vazio: %q %v", s, err)
	}
}

func TestPassphrase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.json")

	var first Box
	if err := first.Unlock(path, "curta"); err == nil {
		t.Fatal("senha curta deveria ser recusada")
	}
	if Initialized(path) {
		t.Fatal("senha recusada não deveria criar o arquivo")
	}
	if err := first.Unlock(path, "uma senha bem longa"); err != nil {
		t.Fatal(err)
	}
	sealed, err := first.Seal("app", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}

	var second Box
	if err := second.Unlock(path, "senha errada mesmo"); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("senha errada: %v", err)
	}
	if !second.Locked() {
		t.Fatal("senha errada não pode destravar")
	}
	if err := second.Unlock(path, "uma senha bem longa"); err != nil {
		t.Fatal(err)
	}
	if env, err := second.Open("app", sealed); err != nil || env["A"] != "1" {
		t.Fatalf("Open após destravar: %v %v", env, err)
	}
}
