package dbs

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"minipaas/internal/deploy"
	"minipaas/internal/docker"
	"minipaas/internal/secrets"
	"minipaas/internal/store"
)

var (
	ErrNotFound = errors.New("banco não encontrado")
	nameRe      = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`)
)

const (
	User     = "app"
	Database = "app"
)

type engine struct {
	image   string
	port    int
	data    string
	envVar  string
	env     func(pass string) map[string]string
	cmd     []string
	ready   []string
	url     func(host string, port int, pass string) string
	dump    []string
	wipe    []string
	restore []string
	dumpExt string
}

var engines = map[string]engine{
	"postgres": {
		image: "postgres:17-alpine", port: 5432, data: "/var/lib/postgresql/data", envVar: "DATABASE_URL",
		env: func(pass string) map[string]string {
			return map[string]string{"POSTGRES_USER": User, "POSTGRES_DB": Database, "POSTGRES_PASSWORD": pass}
		},
		ready: []string{"pg_isready", "-h", "127.0.0.1", "-U", User, "-d", Database},
		url: func(host string, port int, pass string) string {
			return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", User, pass, host, port, Database)
		},
		dump:    []string{"pg_dump", "-U", User, "-d", Database, "--clean", "--if-exists", "--no-owner"},
		wipe:    []string{"psql", "-U", User, "-d", Database, "-v", "ON_ERROR_STOP=1", "-q", "-c", "DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;"},
		restore: []string{"psql", "-U", User, "-d", Database, "-v", "ON_ERROR_STOP=1", "-q"},
		dumpExt: ".sql.gz",
	},
	"mysql": {
		image: "mariadb:11", port: 3306, data: "/var/lib/mysql", envVar: "DATABASE_URL",
		env: func(pass string) map[string]string {
			return map[string]string{"MARIADB_USER": User, "MARIADB_DATABASE": Database, "MARIADB_PASSWORD": pass, "MARIADB_ROOT_PASSWORD": pass}
		},
		ready: []string{"sh", "-c", `mariadb-admin ping -h 127.0.0.1 -uroot -p"$MARIADB_ROOT_PASSWORD" --silent`},
		url: func(host string, port int, pass string) string {
			return fmt.Sprintf("mysql://%s:%s@%s:%d/%s", User, pass, host, port, Database)
		},
		dump:    []string{"sh", "-c", `exec mariadb-dump -uroot -p"$MARIADB_ROOT_PASSWORD" --single-transaction ` + Database},
		wipe:    []string{"sh", "-c", `exec mariadb -uroot -p"$MARIADB_ROOT_PASSWORD" -e "DROP DATABASE IF EXISTS ` + Database + `; CREATE DATABASE ` + Database + `;"`},
		restore: []string{"sh", "-c", `exec mariadb -uroot -p"$MARIADB_ROOT_PASSWORD" ` + Database},
		dumpExt: ".sql.gz",
	},
	"redis": {
		image: "redis:7-alpine", port: 6379, data: "/data", envVar: "REDIS_URL",
		env:   func(pass string) map[string]string { return map[string]string{"REDIS_PASSWORD": pass} },
		cmd:   []string{"sh", "-c", `exec redis-server --requirepass "$REDIS_PASSWORD" --appendonly yes`},
		ready: []string{"sh", "-c", `redis-cli -a "$REDIS_PASSWORD" --no-auth-warning ping | grep -q PONG`},
		url: func(host string, port int, pass string) string {
			return fmt.Sprintf("redis://:%s@%s:%d", pass, host, port)
		},
		dumpExt: ".tgz",
	},
}

func Engines() []string {
	names := make([]string, 0, len(engines))
	for n := range engines {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

type Manager struct {
	Store    *store.Table[store.DB]
	Secrets  *secrets.Box
	Deployer *deploy.Deployer
	Network  string

	mu sync.Mutex
}

func containerName(name string) string { return "minipaas-db-" + name }
func sealContext(name string) string   { return "minipaas/db/" + name }

type Info struct {
	store.DB
	InternalURL string `json:"internal_url"`
	ExternalURL string `json:"external_url"`
	Running     bool   `json:"running"`
}

func (m *Manager) info(ctx context.Context, db store.DB, reveal bool) Info {
	e := engines[db.Engine]
	pass := "••••"
	if reveal {
		if p, err := m.Secrets.OpenText(sealContext(db.Name), db.PasswordEnc); err == nil {
			pass = p
		}
	}
	host := "127.0.0.1"
	if db.Public {
		host = "<IP-do-servidor>"
	}
	view := db
	view.PasswordEnc = ""
	return Info{
		DB:          view,
		InternalURL: e.url(db.ContainerName, e.port, pass),
		ExternalURL: e.url(host, db.HostPort, pass),
		Running:     docker.Running(ctx, db.ContainerID),
	}
}

func (m *Manager) List(ctx context.Context) []Info {
	var out []Info
	for _, db := range m.Store.List() {
		out = append(out, m.info(ctx, db, false))
	}
	return out
}

func (m *Manager) Get(ctx context.Context, name string, reveal bool) (Info, error) {
	db, ok := m.Store.Get(name)
	if !ok {
		return Info{}, ErrNotFound
	}
	if reveal && m.Secrets.Locked() {
		return Info{}, secrets.ErrLocked
	}
	return m.info(ctx, db, reveal), nil
}

func (m *Manager) Create(ctx context.Context, out io.Writer, engineName, name string, public bool, port int) (Info, error) {
	e, ok := engines[engineName]
	if !ok {
		return Info{}, fmt.Errorf("tipo de banco desconhecido %q: use %s", engineName, strings.Join(Engines(), ", "))
	}
	if !nameRe.MatchString(name) {
		return Info{}, fmt.Errorf("nome inválido %q: use letras minúsculas, dígitos e hífen (máx. 30, começando por letra)", name)
	}
	if port < 0 || port > 65535 {
		return Info{}, fmt.Errorf("porta inválida: %d", port)
	}
	if m.Secrets.Locked() {
		return Info{}, secrets.ErrLocked
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.Store.Get(name); exists {
		return Info{}, fmt.Errorf("já existe um banco chamado %s", name)
	}

	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return Info{}, err
	}
	pass := hex.EncodeToString(raw)
	sealed, err := m.Secrets.SealText(sealContext(name), pass)
	if err != nil {
		return Info{}, err
	}
	db := store.DB{
		Name: name, Engine: engineName, Image: e.image,
		ContainerName: containerName(name), Volume: containerName(name),
		PasswordEnc: sealed, Public: public, CreatedAt: time.Now(),
	}
	labels := map[string]string{"minipaas.db": name}
	if err := docker.VolumeCreate(ctx, db.Volume, labels); err != nil {
		return Info{}, err
	}
	addr := "127.0.0.1"
	if public {
		addr = "0.0.0.0"
	}
	if port == 0 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return Info{}, err
		}
		port = l.Addr().(*net.TCPAddr).Port
		l.Close()
	}
	fmt.Fprintf(out, "\n==> Subindo %s (%s); na primeira vez a imagem é baixada\n", db.ContainerName, e.image)
	db.ContainerID, err = docker.Run(ctx, docker.RunOptions{
		Name: db.ContainerName, Image: e.image, Port: e.port,
		Env: e.env(pass), Labels: labels, Volumes: map[string]string{db.Volume: e.data},
		Network: m.Network, PublishAddr: addr, PublishPort: port, Cmd: e.cmd,
	})
	if err != nil {
		_ = docker.Remove(context.Background(), db.ContainerName)
		return Info{}, err
	}
	fmt.Fprintf(out, "\n==> Aguardando o banco aceitar conexões\n")
	if err := m.waitReady(ctx, db, e); err != nil {
		_ = docker.Logs(context.Background(), out, db.ContainerID, 30, false)
		_ = docker.Remove(context.Background(), db.ContainerID)
		return Info{}, err
	}
	if db.HostPort, err = docker.HostPort(ctx, db.ContainerID, e.port); err != nil {
		return Info{}, err
	}
	if err := m.Store.Put(name, db); err != nil {
		return Info{}, err
	}
	return m.info(ctx, db, true), nil
}

func (m *Manager) waitReady(ctx context.Context, db store.DB, e engine) error {
	deadline := time.Now().Add(2 * time.Minute)
	streak := 0
	for {
		if docker.Exec(ctx, db.ContainerID, nil, io.Discard, e.ready...) == nil {
			if streak++; streak >= 2 {
				return nil
			}
		} else {
			streak = 0
		}
		if !docker.Running(ctx, db.ContainerID) {
			return errors.New("o container do banco encerrou logo após iniciar")
		}
		if time.Now().After(deadline) {
			return errors.New("o banco não ficou pronto em 2 minutos")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (m *Manager) Link(ctx context.Context, out io.Writer, name, app, varName string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	db, ok := m.Store.Get(name)
	if !ok {
		return "", false, ErrNotFound
	}
	e := engines[db.Engine]
	if varName == "" {
		varName = e.envVar
	}
	pass, err := m.Secrets.OpenText(sealContext(name), db.PasswordEnc)
	if err != nil {
		return "", false, err
	}
	restarted, err := m.Deployer.SetEnv(ctx, out, app, map[string]string{varName: e.url(db.ContainerName, e.port, pass)}, nil)
	if err != nil {
		return "", false, err
	}
	var links []store.Link
	for _, l := range db.Links {
		if l.App != app || l.Var != varName {
			links = append(links, l)
		}
	}
	db.Links = append(links, store.Link{App: app, Var: varName})
	return varName, restarted, m.Store.Put(name, db)
}

func (m *Manager) Unlink(ctx context.Context, out io.Writer, name, app string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	db, ok := m.Store.Get(name)
	if !ok {
		return ErrNotFound
	}
	var kept []store.Link
	var vars []string
	for _, l := range db.Links {
		if l.App == app {
			vars = append(vars, l.Var)
		} else {
			kept = append(kept, l)
		}
	}
	if len(vars) == 0 {
		return fmt.Errorf("%s não está ligado ao banco %s", app, name)
	}
	if _, err := m.Deployer.SetEnv(ctx, out, app, nil, vars); err != nil && !errors.Is(err, deploy.ErrNotFound) {
		return err
	}
	db.Links = kept
	return m.Store.Put(name, db)
}

func (m *Manager) Remove(ctx context.Context, name string, deleteData, force bool) (keptVolume string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	db, ok := m.Store.Get(name)
	if !ok {
		return "", ErrNotFound
	}
	if len(db.Links) > 0 && !force {
		var apps []string
		for _, l := range db.Links {
			apps = append(apps, l.App)
		}
		return "", fmt.Errorf("o banco %s está ligado a: %s. Desligue com \"minipaas db unlink\" ou use -force", name, strings.Join(apps, ", "))
	}
	if err := docker.Remove(ctx, db.ContainerID); err != nil && docker.Running(ctx, db.ContainerID) {
		return "", err
	}
	if deleteData {
		if err := docker.VolumeRemove(ctx, db.Volume); err != nil {
			return "", fmt.Errorf("o container foi removido, mas não consegui apagar o volume %s: %w", db.Volume, err)
		}
	} else {
		keptVolume = db.Volume
	}
	return keptVolume, m.Store.Delete(name)
}

func (m *Manager) Reconcile(ctx context.Context, logf func(string, ...any)) {
	for _, db := range m.Store.List() {
		if !docker.Running(ctx, db.ContainerID) {
			if err := docker.Start(ctx, db.ContainerID); err != nil {
				logf("banco %s: não consegui religar: %v", db.Name, err)
				continue
			}
		}
		if port, err := docker.HostPort(ctx, db.ContainerID, engines[db.Engine].port); err == nil && port != db.HostPort {
			db.HostPort = port
			_ = m.Store.Put(db.Name, db)
		}
		logf("banco %s (%s) -> porta %d", db.Name, db.Engine, db.HostPort)
	}
}

func (m *Manager) ResealAll() (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, db := range m.Store.List() {
		sealed, err := m.Secrets.Reseal(sealContext(db.Name), db.PasswordEnc)
		if err != nil {
			return n, fmt.Errorf("banco %s: %w", db.Name, err)
		}
		db.PasswordEnc = sealed
		if err := m.Store.Put(db.Name, db); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func (m *Manager) SetBackup(name string, sched *store.Schedule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	db, ok := m.Store.Get(name)
	if !ok {
		return ErrNotFound
	}
	db.Backup = sched
	return m.Store.Put(name, db)
}

func (m *Manager) DumpExt(name string) (string, error) {
	db, ok := m.Store.Get(name)
	if !ok {
		return "", ErrNotFound
	}
	return engines[db.Engine].dumpExt, nil
}

func (m *Manager) Dump(ctx context.Context, name string, w io.Writer) error {
	db, ok := m.Store.Get(name)
	if !ok {
		return ErrNotFound
	}
	e := engines[db.Engine]
	if e.dump == nil {
		if err := docker.Exec(ctx, db.ContainerID, nil, io.Discard, "sh", "-c", `redis-cli -a "$REDIS_PASSWORD" --no-auth-warning save`); err != nil {
			return err
		}
		return docker.VolumeTar(ctx, db.Volume, w)
	}
	zw := gzip.NewWriter(w)
	if err := docker.Exec(ctx, db.ContainerID, nil, zw, e.dump...); err != nil {
		return err
	}
	return zw.Close()
}

func (m *Manager) Restore(ctx context.Context, name string, r io.Reader) error {
	db, ok := m.Store.Get(name)
	if !ok {
		return ErrNotFound
	}
	e := engines[db.Engine]
	if e.restore == nil {
		if err := docker.Stop(ctx, db.ContainerID); err != nil {
			return err
		}
		uerr := docker.VolumeUntar(ctx, db.Volume, r)
		if err := docker.Start(ctx, db.ContainerID); err != nil {
			return fmt.Errorf("não consegui religar o banco: %w (restauração: %v)", err, uerr)
		}
		if uerr != nil {
			return uerr
		}
		return m.waitReady(ctx, db, e)
	}
	zr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("arquivo de backup inválido: %w", err)
	}
	defer zr.Close()
	if _, err := zr.Read(nil); err != nil && err != io.EOF {
		return fmt.Errorf("arquivo de backup inválido: %w", err)
	}
	if err := docker.Exec(ctx, db.ContainerID, nil, io.Discard, e.wipe...); err != nil {
		return fmt.Errorf("limpando o banco antes de restaurar: %w", err)
	}
	return docker.Exec(ctx, db.ContainerID, zr, io.Discard, e.restore...)
}
