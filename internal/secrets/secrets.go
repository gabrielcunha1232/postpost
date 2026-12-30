package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	ErrLocked          = errors.New(`servidor travado: rode "minipaas unlock"`)
	ErrWrongPassphrase = errors.New("senha incorreta")
	ErrDecrypt         = errors.New("não consegui decifrar as variáveis: a chave mestra não é a que as cifrou")
)

const (
	keySize       = 32
	pbkdf2Iter    = 600_000
	MinPassphrase = 12
)

type Box struct {
	mu   sync.RWMutex
	aead cipher.AEAD
	old  cipher.AEAD
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("a chave mestra deve ter %d bytes, tem %d", keySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (b *Box) SetKey(key []byte) error {
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.aead = aead
	b.mu.Unlock()
	return nil
}

func (b *Box) Locked() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.aead == nil
}

func seal(aead cipher.AEAD, plaintext []byte, context string) (string, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, plaintext, []byte(context))), nil
}

func open(aead cipher.AEAD, sealed, context string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < aead.NonceSize() {
		return nil, ErrDecrypt
	}
	plaintext, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(context))
	if err != nil {
		return nil, ErrDecrypt
	}
	return plaintext, nil
}

func envContext(app string) string { return "minipaas/env/" + app }

func (b *Box) Seal(app string, env map[string]string) (string, error) {
	if len(env) == 0 {
		return "", nil
	}
	b.mu.RLock()
	aead := b.aead
	b.mu.RUnlock()
	if aead == nil {
		return "", ErrLocked
	}
	plaintext, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	return seal(aead, plaintext, envContext(app))
}

func (b *Box) Open(app, sealed string) (map[string]string, error) {
	env := map[string]string{}
	if sealed == "" {
		return env, nil
	}
	b.mu.RLock()
	aead := b.aead
	b.mu.RUnlock()
	if aead == nil {
		return nil, ErrLocked
	}
	plaintext, err := b.openAny(aead, sealed, envContext(app))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(plaintext, &env); err != nil {
		return nil, err
	}
	return env, nil
}

func (b *Box) SealText(context, text string) (string, error) {
	if text == "" {
		return "", nil
	}
	b.mu.RLock()
	aead := b.aead
	b.mu.RUnlock()
	if aead == nil {
		return "", ErrLocked
	}
	return seal(aead, []byte(text), context)
}

func (b *Box) OpenText(context, sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	b.mu.RLock()
	aead := b.aead
	b.mu.RUnlock()
	if aead == nil {
		return "", ErrLocked
	}
	plaintext, err := b.openAny(aead, sealed, context)
	return string(plaintext), err
}

func DecodeKey(s string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(key) != keySize {
		return nil, fmt.Errorf("chave mestra inválida: esperava %d bytes em base64", keySize)
	}
	return key, nil
}

func LoadOrCreateKey(path string) (key []byte, created bool, err error) {
	if b, err := os.ReadFile(path); err == nil {
		key, err := DecodeKey(string(b))
		return key, false, err
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	key = make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n"); err != nil {
		return nil, false, err
	}
	return key, true, nil
}

type lockFile struct {
	Salt  string `json:"salt"`
	Iter  int    `json:"iter"`
	Check string `json:"check"`
}

const checkContext = "minipaas/check"

func Initialized(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (b *Box) Unlock(path, passphrase string) error {
	var lf lockFile
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if len(passphrase) < MinPassphrase {
			return fmt.Errorf("a senha precisa de pelo menos %d caracteres", MinPassphrase)
		}
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return err
		}
		lf = lockFile{Salt: base64.StdEncoding.EncodeToString(salt), Iter: pbkdf2Iter}
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(raw, &lf); err != nil {
			return fmt.Errorf("%s corrompido: %w", path, err)
		}
	}

	salt, err := base64.StdEncoding.DecodeString(lf.Salt)
	if err != nil || lf.Iter < 1 {
		return fmt.Errorf("%s corrompido", path)
	}
	key, err := pbkdf2.Key(sha256.New, passphrase, salt, lf.Iter, keySize)
	if err != nil {
		return err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}

	if lf.Check == "" {
		if lf.Check, err = seal(aead, []byte("ok"), checkContext); err != nil {
			return err
		}
		out, _ := json.MarshalIndent(lf, "", "  ")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, out, 0o600); err != nil {
			return err
		}
	} else if _, err := open(aead, lf.Check, checkContext); err != nil {
		return ErrWrongPassphrase
	}

	b.mu.Lock()
	b.aead = aead
	b.mu.Unlock()
	return nil
}

func (b *Box) SetOldKey(key []byte) error {
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.old = aead
	b.mu.Unlock()
	return nil
}

func (b *Box) DropOld() {
	b.mu.Lock()
	b.old = nil
	b.mu.Unlock()
}

func (b *Box) openAny(aead cipher.AEAD, sealed, context string) ([]byte, error) {
	plaintext, err := open(aead, sealed, context)
	if err == nil {
		return plaintext, nil
	}
	b.mu.RLock()
	old := b.old
	b.mu.RUnlock()
	if old == nil {
		return nil, err
	}
	return open(old, sealed, context)
}

func (b *Box) Reseal(context, sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	b.mu.RLock()
	aead := b.aead
	b.mu.RUnlock()
	if aead == nil {
		return "", ErrLocked
	}
	plaintext, err := b.openAny(aead, sealed, context)
	if err != nil {
		return "", err
	}
	return seal(aead, plaintext, context)
}

func (b *Box) ResealEnv(app, sealed string) (string, error) {
	return b.Reseal(envContext(app), sealed)
}

func NewKey() ([]byte, error) {
	key := make([]byte, keySize)
	_, err := rand.Read(key)
	return key, err
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func WriteKeyFile(path string, key []byte) error {
	return writeAtomic(path, []byte(base64.StdEncoding.EncodeToString(key)+"\n"))
}

func ReadKeyFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return DecodeKey(string(b))
}

func ReadLockKey(path, passphrase string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var lf lockFile
	if err := json.Unmarshal(raw, &lf); err != nil {
		return nil, fmt.Errorf("%s corrompido: %w", path, err)
	}
	salt, err := base64.StdEncoding.DecodeString(lf.Salt)
	if err != nil || lf.Iter < 1 {
		return nil, fmt.Errorf("%s corrompido", path)
	}
	key, err := pbkdf2.Key(sha256.New, passphrase, salt, lf.Iter, keySize)
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	if _, err := open(aead, lf.Check, checkContext); err != nil {
		return nil, ErrWrongPassphrase
	}
	return key, nil
}

func WriteLock(path, passphrase string) ([]byte, error) {
	if len(passphrase) < MinPassphrase {
		return nil, fmt.Errorf("a senha precisa de pelo menos %d caracteres", MinPassphrase)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key, err := pbkdf2.Key(sha256.New, passphrase, salt, pbkdf2Iter, keySize)
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	check, err := seal(aead, []byte("ok"), checkContext)
	if err != nil {
		return nil, err
	}
	out, _ := json.MarshalIndent(lockFile{Salt: base64.StdEncoding.EncodeToString(salt), Iter: pbkdf2Iter, Check: check}, "", "  ")
	return key, writeAtomic(path, out)
}
