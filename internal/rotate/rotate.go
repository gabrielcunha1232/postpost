package rotate

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"minipaas/internal/dbs"
	"minipaas/internal/deploy"
	"minipaas/internal/secrets"
)

const (
	ModeFile   = "file"
	ModeLocked = "locked"
	ModeEnv    = "env"
)

type Rotator struct {
	Box      *secrets.Box
	Deployer *deploy.Deployer
	DBs      *dbs.Manager
	Mode     string
	KeyFile  string
	LockFile string

	mu sync.Mutex
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func copyFile(from, to string) error {
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, b, 0o600)
}

func (r *Rotator) oldPath() string {
	if r.Mode == ModeLocked {
		return r.LockFile + ".old"
	}
	return r.KeyFile + ".old"
}

func (r *Rotator) Pending() bool {
	return r.Mode != ModeEnv && exists(r.oldPath())
}

func (r *Rotator) finish() (int, error) {
	apps, err := r.Deployer.ResealAll()
	if err != nil {
		return 0, err
	}
	bancos, err := r.DBs.ResealAll()
	if err != nil {
		return 0, err
	}
	if err := os.Remove(r.oldPath()); err != nil {
		return 0, err
	}
	r.Box.DropOld()
	return apps + bancos, nil
}

func (r *Rotator) Resume() (bool, error) {
	if r.Mode != ModeFile || !r.Pending() {
		return false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	oldKey, err := secrets.ReadKeyFile(r.oldPath())
	if err != nil {
		return false, err
	}
	if err := r.Box.SetOldKey(oldKey); err != nil {
		return false, err
	}
	_, err = r.finish()
	return err == nil, err
}

func (r *Rotator) Rotate(oldPass, newPass string) (int, error) {
	if r.Mode == ModeEnv {
		return 0, errors.New("a chave vem da variável MINIPAAS_MASTER_KEY, que o servidor não consegue trocar sozinho; passe a usar o arquivo de chave (-key-file) para ter rotação")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	unlock, err := r.Deployer.LockAll()
	if err != nil {
		return 0, err
	}
	defer unlock()

	var oldKey, newKey []byte
	if r.Mode == ModeLocked {
		if exists(r.oldPath()) {
			if oldKey, err = secrets.ReadLockKey(r.oldPath(), oldPass); err != nil {
				return 0, fmt.Errorf("senha antiga: %w", err)
			}
			if newKey, err = secrets.ReadLockKey(r.LockFile, newPass); err != nil {
				return 0, fmt.Errorf("senha nova (há uma rotação interrompida; informe a mesma senha nova daquela vez): %w", err)
			}
		} else {
			if oldKey, err = secrets.ReadLockKey(r.LockFile, oldPass); err != nil {
				return 0, fmt.Errorf("senha atual: %w", err)
			}
			if len(newPass) < secrets.MinPassphrase {
				return 0, fmt.Errorf("a senha nova precisa de pelo menos %d caracteres", secrets.MinPassphrase)
			}
			if err := copyFile(r.LockFile, r.oldPath()); err != nil {
				return 0, err
			}
			if newKey, err = secrets.WriteLock(r.LockFile, newPass); err != nil {
				return 0, err
			}
		}
	} else {
		if exists(r.oldPath()) {
			if oldKey, err = secrets.ReadKeyFile(r.oldPath()); err != nil {
				return 0, err
			}
			if err := r.Box.SetOldKey(oldKey); err != nil {
				return 0, err
			}
			if _, err := r.finish(); err != nil {
				return 0, fmt.Errorf("concluindo a rotação anterior: %w", err)
			}
		}
		if oldKey, err = secrets.ReadKeyFile(r.KeyFile); err != nil {
			return 0, err
		}
		if newKey, err = secrets.NewKey(); err != nil {
			return 0, err
		}
		if err := secrets.WriteKeyFile(r.oldPath(), oldKey); err != nil {
			return 0, err
		}
		if err := secrets.WriteKeyFile(r.KeyFile, newKey); err != nil {
			return 0, err
		}
	}
	if err := r.Box.SetOldKey(oldKey); err != nil {
		return 0, err
	}
	if err := r.Box.SetKey(newKey); err != nil {
		return 0, err
	}
	return r.finish()
}
