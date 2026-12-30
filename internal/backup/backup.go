package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"minipaas/internal/dbs"
	"minipaas/internal/deploy"
	"minipaas/internal/docker"
	"minipaas/internal/store"
)

type Manager struct {
	Dir      string
	Apps     *store.Store
	DBs      *dbs.Manager
	Deployer *deploy.Deployer

	mu sync.Mutex
}

type File struct {
	Name string    `json:"name"`
	Size int64     `json:"size"`
	At   time.Time `json:"at"`
}

var (
	slugRe = regexp.MustCompile(`[^a-z0-9]+`)
	fileRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func slug(p string) string {
	return strings.Trim(slugRe.ReplaceAllString(strings.ToLower(p), "-"), "-")
}

func parseTarget(target string) (kind, name string) {
	if db, ok := strings.CutPrefix(target, "db:"); ok {
		return "db", db
	}
	return "app", target
}

func (m *Manager) dir(target string) string {
	kind, name := parseTarget(target)
	return filepath.Join(m.Dir, kind+"-"+name)
}

func (m *Manager) create(target, name string) (*os.File, error) {
	dir := m.dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func (m *Manager) write(target, name string, fill func(w io.Writer) error) (File, error) {
	f, err := m.create(target, name)
	if err != nil {
		return File{}, err
	}
	err = fill(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return File{}, err
	}
	st, err := os.Stat(f.Name())
	if err != nil {
		return File{}, err
	}
	return File{Name: name, Size: st.Size(), At: st.ModTime()}, nil
}

func (m *Manager) Run(ctx context.Context, out io.Writer, target string, live bool) ([]File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stamp := time.Now().Format("20060102-150405")
	kind, name := parseTarget(target)

	if kind == "db" {
		ext, err := m.DBs.DumpExt(name)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(out, "\n==> Exportando o banco %s\n", name)
		f, err := m.write(target, stamp+ext, func(w io.Writer) error { return m.DBs.Dump(ctx, name, w) })
		if err != nil {
			return nil, err
		}
		return []File{f}, nil
	}

	var files []File
	err := m.Deployer.WithStopped(ctx, name, !live, func(app store.App) error {
		if len(app.Volumes) == 0 {
			return fmt.Errorf("%s não tem volumes: não há dados para guardar", name)
		}
		if !live {
			fmt.Fprintf(out, "\n==> %s parado durante a cópia, para o backup sair consistente\n", name)
		}
		for _, v := range app.Volumes {
			fmt.Fprintf(out, "\n==> Copiando o volume de %s\n", v.Path)
			f, err := m.write(target, stamp+"_"+slug(v.Path)+".tgz", func(w io.Writer) error { return docker.VolumeTar(ctx, v.Name, w) })
			if err != nil {
				return err
			}
			files = append(files, f)
		}
		return nil
	})
	return files, err
}

func (m *Manager) List(target string) ([]File, error) {
	entries, err := os.ReadDir(m.dir(target))
	if errors.Is(err, os.ErrNotExist) {
		return []File{}, nil
	}
	if err != nil {
		return nil, err
	}
	files := []File{}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			files = append(files, File{Name: e.Name(), Size: info.Size(), At: info.ModTime()})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name > files[j].Name })
	return files, nil
}

func (m *Manager) Restore(ctx context.Context, out io.Writer, target, file string) error {
	if !fileRe.MatchString(file) {
		return fmt.Errorf("nome de arquivo inválido: %q", file)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f, err := os.Open(filepath.Join(m.dir(target), file))
	if err != nil {
		return fmt.Errorf("backup %s não encontrado (veja minipaas backup list %s)", file, target)
	}
	defer f.Close()

	kind, name := parseTarget(target)
	if kind == "db" {
		fmt.Fprintf(out, "\n==> Restaurando o banco %s a partir de %s\n", name, file)
		return m.DBs.Restore(ctx, name, f)
	}
	return m.Deployer.WithStopped(ctx, name, true, func(app store.App) error {
		for _, v := range app.Volumes {
			if strings.HasSuffix(file, "_"+slug(v.Path)+".tgz") {
				fmt.Fprintf(out, "\n==> %s parado; substituindo o conteúdo de %s por %s\n", name, v.Path, file)
				return docker.VolumeUntar(ctx, v.Name, f)
			}
		}
		return fmt.Errorf("%s não corresponde a nenhum volume atual de %s", file, name)
	})
}

func (m *Manager) prune(target string, keep int) {
	if keep < 1 {
		return
	}
	files, err := m.List(target)
	if err != nil {
		return
	}
	stamps := []string{}
	for _, f := range files {
		stamp, _, _ := strings.Cut(strings.SplitN(f.Name, ".", 2)[0], "_")
		if len(stamps) == 0 || stamps[len(stamps)-1] != stamp {
			stamps = append(stamps, stamp)
		}
	}
	if len(stamps) <= keep {
		return
	}
	old := map[string]bool{}
	for _, s := range stamps[keep:] {
		old[s] = true
	}
	for _, f := range files {
		stamp, _, _ := strings.Cut(strings.SplitN(f.Name, ".", 2)[0], "_")
		if old[stamp] {
			_ = os.Remove(filepath.Join(m.dir(target), f.Name))
		}
	}
}

func (m *Manager) schedule(target string) (*store.Schedule, error) {
	kind, name := parseTarget(target)
	if kind == "db" {
		db, ok := m.DBs.Store.Get(name)
		if !ok {
			return nil, dbs.ErrNotFound
		}
		return db.Backup, nil
	}
	app, ok := m.Apps.Get(name)
	if !ok {
		return nil, deploy.ErrNotFound
	}
	return app.Backup, nil
}

func (m *Manager) save(target string, sched *store.Schedule) error {
	kind, name := parseTarget(target)
	if kind == "db" {
		return m.DBs.SetBackup(name, sched)
	}
	return m.Deployer.SetBackup(name, sched)
}

func (m *Manager) Schedule(target string) (*store.Schedule, error) { return m.schedule(target) }

func (m *Manager) SetSchedule(target string, every time.Duration, keep int, live, off bool) error {
	if _, err := m.schedule(target); err != nil {
		return err
	}
	if off {
		return m.save(target, nil)
	}
	if every < time.Hour {
		return errors.New("intervalo mínimo: 1h")
	}
	if keep < 1 {
		return errors.New("guarde pelo menos 1 backup")
	}
	return m.save(target, &store.Schedule{Every: every.String(), Keep: keep, Live: live})
}

func (m *Manager) Tick(ctx context.Context, logf func(string, ...any)) {
	targets := map[string]*store.Schedule{}
	for _, app := range m.Apps.List() {
		if app.Backup != nil {
			targets[app.Name] = app.Backup
		}
	}
	for _, db := range m.DBs.Store.List() {
		if db.Backup != nil {
			targets["db:"+db.Name] = db.Backup
		}
	}
	for target, sched := range targets {
		every, err := time.ParseDuration(sched.Every)
		if err != nil || time.Since(sched.Last) < every {
			continue
		}
		files, err := m.Run(ctx, io.Discard, target, sched.Live)
		next := *sched
		next.Last = time.Now()
		_ = m.save(target, &next)
		if err != nil {
			logf("backup agendado de %s falhou: %v", target, err)
			continue
		}
		m.prune(target, sched.Keep)
		logf("backup agendado de %s concluído (%d arquivo(s))", target, len(files))
	}
}
