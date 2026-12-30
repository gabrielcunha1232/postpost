package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"minipaas/internal/builder"
	"minipaas/internal/docker"
	"minipaas/internal/envfile"
	"minipaas/internal/proxy"
	"minipaas/internal/secrets"
	"minipaas/internal/store"
)

type Request struct {
	Name   string            `json:"name"`
	Repo   string            `json:"repo"`
	Branch string            `json:"branch"`
	Port   int               `json:"port"`
	Env    map[string]string `json:"env"`
	Unset  []string          `json:"unset"`

	SkipEnvCheck bool `json:"skip_env_check"`
}

var (
	nameRe   = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	ErrNotFound = errors.New("app não encontrado")
)

type Deployer struct {
	Store         *store.Store
	Proxy         *proxy.Proxy
	Secrets       *secrets.Box
	DataDir       string
	BaseDomain    string
	HealthTimeout time.Duration

	locks    sync.Map
	domainMu sync.Mutex
}

func ValidName(name string) bool { return nameRe.MatchString(name) }

func (d *Deployer) lock(name string) (unlock func(), ok bool) {
	m, _ := d.locks.LoadOrStore(name, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	if !mu.TryLock() {
		return nil, false
	}
	return mu.Unlock, true
}

func (d *Deployer) Deploy(ctx context.Context, out io.Writer, req Request) error {
	if !ValidName(req.Name) {
		return fmt.Errorf("nome inválido %q: use letras minúsculas, dígitos e hífen (máx. 40, começando por letra)", req.Name)
	}
	unlock, ok := d.lock(req.Name)
	if !ok {
		return fmt.Errorf("já existe um deploy de %q em andamento", req.Name)
	}
	defer unlock()

	prev, hadPrev := d.Store.Get(req.Name)
	app := prev
	app.Name = req.Name
	if req.Repo != "" {
		app.Repo = req.Repo
	}
	if req.Branch != "" {
		app.Branch = req.Branch
	}
	if req.Port != 0 {
		app.Port = req.Port
	}

	if d.Secrets.Locked() {
		return secrets.ErrLocked
	}
	stored, err := d.Secrets.Open(app.Name, prev.EnvEnc)
	if err != nil {
		return err
	}
	appEnv, err := mergeEnv(stored, req.Env, req.Unset)
	if err != nil {
		return err
	}
	if app.EnvEnc, err = d.Secrets.Seal(app.Name, appEnv); err != nil {
		return err
	}
	if app.Port == 0 {
		app.Port = 8080
	}
	if app.Repo == "" {
		return errors.New("informe o repositório Git")
	}
	if strings.HasPrefix(app.Repo, "-") || strings.HasPrefix(app.Branch, "-") {
		return errors.New("repositório/branch não podem começar com '-'")
	}
	if app.Port < 1 || app.Port > 65535 {
		return fmt.Errorf("porta inválida: %d", app.Port)
	}

	step := func(format string, a ...any) { logStep(out, format, a...) }

	fail := func(err error) error {
		app.LastError = err.Error()
		if !hadPrev || prev.ContainerID == "" {
			app.Status = "failed"
		}
		_ = d.Store.Put(app)
		return err
	}
	if !hadPrev {
		app.Status = "deploying"
		if err := d.Store.Put(app); err != nil {
			return err
		}
	}

	step("Clonando %s", app.Repo)
	srcDir := filepath.Join(d.DataDir, "repos", app.Name)
	gitAuth, err := d.Secrets.OpenText(gitContext(app.Name), app.GitAuthEnc)
	if err != nil {
		return fail(err)
	}
	commit, err := clone(ctx, out, app.Repo, app.Branch, srcDir, gitAuth)
	if err != nil {
		switch {
		case gitAuth != "":
			err = fmt.Errorf("%w — confira a URL e se o token guardado ainda vale e tem acesso de leitura a este repositório", err)
		case strings.HasPrefix(app.Repo, "http"):
			err = fmt.Errorf("%w — se o repositório é privado, cadastre um token: minipaas git-auth set %s", err, app.Name)
		}
		return fail(err)
	}

	if _, err := os.Stat(filepath.Join(srcDir, ".env")); err == nil {
		step("AVISO: o repositório tem um .env commitado. Segredos não devem ficar no Git — remova o arquivo, troque os valores expostos e use \"minipaas env\".")
	}
	if file, wanted := exampleEnv(srcDir); file != "" {
		var missing []string
		for _, k := range wanted {
			if _, ok := appEnv[k]; !ok && k != "PORT" {
				missing = append(missing, k)
			}
		}
		switch {
		case len(missing) == 0:
			step("Variáveis conferidas com o %s do repositório: todas as %d definidas", file, len(wanted))
		case req.SkipEnvCheck:
			step("AVISO: o %s lista variáveis não definidas: %s", file, strings.Join(missing, ", "))
		default:
			return fail(fmt.Errorf("o %s do repositório lista variáveis que este app ainda não tem: %s — defina com \"minipaas env set %s CHAVE\" (ou, se forem opcionais, faça o deploy com -no-env-check)",
				file, strings.Join(missing, ", "), app.Name))
		}
	}

	plan, err := builder.Detect(srcDir, app.Port)
	if err != nil {
		return fail(err)
	}
	dockerfile := ""
	if plan.Dockerfile != "" {
		dockerfile = filepath.Join(d.DataDir, "build", app.Name+".Dockerfile")
		if err := os.MkdirAll(filepath.Dir(dockerfile), 0o755); err != nil {
			return fail(err)
		}
		if err := os.WriteFile(dockerfile, []byte(plan.Dockerfile), 0o644); err != nil {
			return fail(err)
		}
		step("Stack detectada: %s (Dockerfile gerado em %s)", plan.Kind, dockerfile)
	} else {
		step("Usando o Dockerfile do repositório")
	}

	image := fmt.Sprintf("minipaas/%s:%s", app.Name, commit)
	step("Construindo a imagem %s", image)
	if err := docker.Build(ctx, out, srcDir, dockerfile, image); err != nil {
		return fail(err)
	}

	for _, declared := range docker.ImageVolumes(ctx, image) {
		if !hasVolume(app.Volumes, declared) {
			step("AVISO: a imagem guarda dados em %s, mas o app não tem volume nesse caminho — eles se perdem a cada deploy. Para persistir: minipaas volume add %s %s", declared, app.Name, declared)
		}
	}

	if err := d.swap(ctx, out, &app, prev, image, appEnv, nil); err != nil {
		if image != prev.Image {
			_ = docker.RemoveImage(context.Background(), image)
		}
		return fail(err)
	}
	app.Kind = plan.Kind
	app.Image = image
	app.Commit = commit
	app.DeployedAt = time.Now()
	if err := d.Store.Put(app); err != nil {
		return err
	}

	if hadPrev && prev.ContainerID != "" {
		step("Removendo o container anterior %s", prev.ContainerName)
		_ = docker.Remove(context.Background(), prev.ContainerID)
		if prev.Image != "" && prev.Image != image {
			_ = docker.RemoveImage(context.Background(), prev.Image)
		}
	}
	return nil
}

func logStep(out io.Writer, format string, a ...any) {
	fmt.Fprintf(out, "\n==> "+format+"\n", a...)
}

func mergeEnv(stored, set map[string]string, unset []string) (map[string]string, error) {
	merged := map[string]string{}
	for k, v := range stored {
		merged[k] = v
	}
	for k, v := range set {
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("nome de variável inválido: %q", k)
		}
		if k == "PORT" {
			return nil, errors.New("PORT é definida pelo minipaas; para mudar a porta use -port no deploy")
		}
		merged[k] = v
	}
	for _, k := range unset {
		delete(merged, k)
	}
	return merged, nil
}

func (d *Deployer) swap(ctx context.Context, out io.Writer, app *store.App, prev store.App, image string, env map[string]string, beforeStart func() error) error {
	recreate := len(app.Volumes) > 0 && prev.ContainerID != ""
	if recreate {
		logStep(out, "App com volume: parando %s antes de subir o novo, para não haver dois processos gravando nos mesmos dados (alguns segundos fora do ar)", prev.ContainerName)
		if err := docker.Stop(ctx, prev.ContainerID); err != nil {
			logStep(out, "aviso: %v", err)
		}
	}
	var id, cname string
	var hostPort int
	var err error
	if beforeStart != nil && recreate {
		err = beforeStart()
	}
	if err == nil {
		id, cname, hostPort, err = d.launch(ctx, out, app.Name, image, app.Port, env, app.Volumes)
	}
	if err != nil {
		if recreate {
			logStep(out, "Religando o container anterior %s", prev.ContainerName)
			port, rerr := d.resume(prev)
			if rerr != nil {
				return fmt.Errorf("%w — e NÃO consegui religar a versão anterior: %v", err, rerr)
			}
			app.HostPort = port
		}
		return err
	}
	d.Proxy.Set(app.Name, hostPort)
	app.ContainerID, app.ContainerName, app.HostPort = id, cname, hostPort
	app.Status, app.LastError = "running", ""
	return nil
}

func (d *Deployer) resume(prev store.App) (hostPort int, err error) {
	ctx := context.Background()
	if err := docker.Start(ctx, prev.ContainerID); err != nil {
		return 0, err
	}
	if hostPort, err = docker.HostPort(ctx, prev.ContainerID, prev.Port); err != nil {
		return 0, err
	}
	d.Proxy.Set(prev.Name, hostPort)
	return hostPort, nil
}

func (d *Deployer) launch(ctx context.Context, out io.Writer, name, image string, port int, appEnv map[string]string, volumes []store.Volume) (id, cname string, hostPort int, err error) {
	cname = fmt.Sprintf("minipaas-%s-%d", name, time.Now().UnixMilli())
	logStep(out, "Subindo o container %s", cname)
	env := map[string]string{}
	for k, v := range appEnv {
		env[k] = v
	}
	env["PORT"] = fmt.Sprint(port)
	mounts := map[string]string{}
	for _, v := range volumes {
		mounts[v.Name] = v.Path
	}
	id, err = docker.Run(ctx, docker.RunOptions{
		Name:    cname,
		Image:   image,
		Port:    port,
		Env:     env,
		Labels:  map[string]string{"minipaas.app": name},
		Volumes: mounts,
	})
	if err != nil {
		_ = docker.Remove(context.Background(), cname)
		return "", "", 0, err
	}
	hostPort, err = docker.HostPort(ctx, id, port)
	if err == nil {
		logStep(out, "Aguardando o app responder em 127.0.0.1:%d (porta %d do container)", hostPort, port)
		err = d.waitHealthy(ctx, id, hostPort)
	}
	if err != nil {
		logStep(out, "O container novo não ficou saudável. Últimos logs:")
		_ = docker.Logs(context.Background(), out, id, 50, false)
		_ = docker.Remove(context.Background(), id)
		return "", "", 0, err
	}
	return id, cname, hostPort, nil
}

func (d *Deployer) Env(name string) (map[string]string, error) {
	app, found := d.Store.Get(name)
	if !found {
		return nil, ErrNotFound
	}
	return d.Secrets.Open(name, app.EnvEnc)
}

func (d *Deployer) reconfigure(ctx context.Context, out io.Writer, name, what string,
	change func(app *store.App, env map[string]string) (newEnv map[string]string, beforeStart func() error, err error)) (restarted bool, err error) {
	if !ValidName(name) {
		return false, fmt.Errorf("nome de app inválido: %q", name)
	}
	if d.Secrets.Locked() {
		return false, secrets.ErrLocked
	}
	unlock, ok := d.lock(name)
	if !ok {
		return false, fmt.Errorf("há um deploy de %q em andamento", name)
	}
	defer unlock()

	app, found := d.Store.Get(name)
	if !found {
		app = store.App{Name: name, Status: "new"}
	}
	prev := app
	stored, err := d.Secrets.Open(name, app.EnvEnc)
	if err != nil {
		return false, err
	}
	env, beforeStart, err := change(&app, stored)
	if err != nil {
		return false, err
	}
	if app.EnvEnc, err = d.Secrets.Seal(name, env); err != nil {
		return false, err
	}

	if app.ContainerID == "" || app.Image == "" {
		return false, d.Store.Put(app)
	}

	logStep(out, "Reiniciando %s para aplicar %s (mesma imagem, %s)", name, what, app.Image)
	if err := d.swap(ctx, out, &app, prev, app.Image, env, beforeStart); err != nil {
		if app.HostPort != prev.HostPort {
			prev.HostPort = app.HostPort
			_ = d.Store.Put(prev)
		}
		return false, fmt.Errorf("nada foi alterado e o app segue como estava: %w", err)
	}
	if err := d.Store.Put(app); err != nil {
		return false, err
	}
	logStep(out, "Removendo o container anterior %s", prev.ContainerName)
	_ = docker.Remove(context.Background(), prev.ContainerID)
	return true, nil
}

func (d *Deployer) SetEnv(ctx context.Context, out io.Writer, name string, set map[string]string, unset []string) (restarted bool, err error) {
	return d.reconfigure(ctx, out, name, "as novas variáveis", func(_ *store.App, env map[string]string) (map[string]string, func() error, error) {
		merged, err := mergeEnv(env, set, unset)
		return merged, nil, err
	})
}

var (
	volPathRe = regexp.MustCompile(`^/[A-Za-z0-9._/-]*[A-Za-z0-9._-]$`)
	slugRe    = regexp.MustCompile(`[^a-z0-9]+`)
)

func cleanVolumePath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("caminho de volume inválido %q: use um caminho absoluto do container, como /app/data", p)
	}
	p = path.Clean(p)
	if !volPathRe.MatchString(p) {
		return "", fmt.Errorf("caminho de volume inválido %q: use só letras, dígitos, ponto, hífen, sublinhado e barras", p)
	}
	for _, sys := range []string{"/proc", "/sys", "/dev", "/etc", "/bin", "/sbin", "/lib", "/usr"} {
		if p == sys || strings.HasPrefix(p, sys+"/") {
			return "", fmt.Errorf("não dá para montar um volume em %s: é um diretório do sistema", p)
		}
	}
	return p, nil
}

func volumeName(app, p string) string {
	slug := strings.Trim(slugRe.ReplaceAllString(strings.ToLower(p), "-"), "-")
	if len(slug) > 30 {
		slug = slug[:30]
	}
	sum := sha256.Sum256([]byte(p))
	return fmt.Sprintf("minipaas-%s-%s-%x", app, slug, sum[:3])
}

func hasVolume(vols []store.Volume, p string) bool {
	for _, v := range vols {
		if v.Path == path.Clean(p) {
			return true
		}
	}
	return false
}

func (d *Deployer) Volumes(name string) ([]store.Volume, error) {
	app, found := d.Store.Get(name)
	if !found {
		return nil, ErrNotFound
	}
	return app.Volumes, nil
}

func (d *Deployer) AddVolume(ctx context.Context, out io.Writer, name, mountPath string) (vol store.Volume, restarted bool, err error) {
	p, err := cleanVolumePath(mountPath)
	if err != nil {
		return vol, false, err
	}
	vol = store.Volume{Name: volumeName(name, p), Path: p}
	seeded := false
	restarted, err = d.reconfigure(ctx, out, name, "o volume em "+p, func(app *store.App, env map[string]string) (map[string]string, func() error, error) {
		for _, v := range app.Volumes {
			if v.Path == p {
				return nil, nil, fmt.Errorf("%s já tem um volume em %s", name, p)
			}
			if strings.HasPrefix(p, v.Path+"/") || strings.HasPrefix(v.Path, p+"/") {
				return nil, nil, fmt.Errorf("%s ficaria dentro de (ou conteria) o volume que já existe em %s", p, v.Path)
			}
		}
		if err := docker.VolumeCreate(ctx, vol.Name, map[string]string{"minipaas.app": name, "minipaas.path": p}); err != nil {
			return nil, nil, err
		}
		app.Volumes = append(append([]store.Volume{}, app.Volumes...), vol)

		running := app.ContainerID
		seed := func() error {
			logStep(out, "Copiando os dados atuais de %s para o volume", p)
			copied, err := docker.SeedVolume(ctx, running, p, vol.Name)
			seeded = copied || err != nil
			switch {
			case err != nil:
				return err
			case copied:
				fmt.Fprintln(out, "dados copiados")
			default:
				fmt.Fprintln(out, "nada copiado: o volume já tinha conteúdo (mantido) ou o diretório não existia no container")
			}
			return nil
		}
		return env, seed, nil
	})
	if err != nil && seeded {

		_ = docker.VolumeRemove(context.Background(), vol.Name)
	}
	return vol, restarted, err
}

func (d *Deployer) RemoveVolume(ctx context.Context, out io.Writer, name, mountPath string, deleteData bool) (vol store.Volume, restarted bool, err error) {
	p := path.Clean(strings.TrimSpace(mountPath))
	restarted, err = d.reconfigure(ctx, out, name, "a remoção do volume em "+p, func(app *store.App, env map[string]string) (map[string]string, func() error, error) {
		var kept []store.Volume
		for _, v := range app.Volumes {
			if v.Path == p {
				vol = v
			} else {
				kept = append(kept, v)
			}
		}
		if vol.Name == "" {
			return nil, nil, fmt.Errorf("%s não tem volume em %s", name, p)
		}
		app.Volumes = kept
		return env, nil, nil
	})
	if err != nil {
		return vol, false, err
	}
	if deleteData {
		if err := docker.VolumeRemove(context.Background(), vol.Name); err != nil {
			return vol, restarted, fmt.Errorf("o volume foi desligado do app, mas não consegui apagar os dados: %w", err)
		}
	}
	return vol, restarted, nil
}

func (d *Deployer) MigrateLegacy(logf func(string, ...any)) {
	if d.Secrets.Locked() {
		return
	}
	for _, app := range d.Store.List() {
		if len(app.LegacyEnv) == 0 {
			continue
		}
		stored, err := d.Secrets.Open(app.Name, app.EnvEnc)
		if err != nil {
			logf("%s: não consegui migrar as variáveis: %v", app.Name, err)
			continue
		}
		for k, v := range app.LegacyEnv {
			if _, exists := stored[k]; !exists {
				stored[k] = v
			}
		}
		sealed, err := d.Secrets.Seal(app.Name, stored)
		if err != nil {
			logf("%s: não consegui migrar as variáveis: %v", app.Name, err)
			continue
		}
		app.EnvEnc, app.LegacyEnv = sealed, nil
		if err := d.Store.Put(app); err == nil {
			logf("%s: %d variável(is) em texto puro foram cifradas", app.Name, len(stored))
		}
	}
}

func gitContext(app string) string { return "minipaas/git/" + app }

func (d *Deployer) SetGitAuth(name, token string) error {
	if !ValidName(name) {
		return fmt.Errorf("nome de app inválido: %q", name)
	}
	if d.Secrets.Locked() {
		return secrets.ErrLocked
	}
	unlock, ok := d.lock(name)
	if !ok {
		return fmt.Errorf("há um deploy de %q em andamento", name)
	}
	defer unlock()

	app, found := d.Store.Get(name)
	if !found {
		if token == "" {
			return ErrNotFound
		}
		app = store.App{Name: name, Status: "new"}
	}
	sealed, err := d.Secrets.SealText(gitContext(name), strings.TrimSpace(token))
	if err != nil {
		return err
	}
	app.GitAuthEnc = sealed
	return d.Store.Put(app)
}

func exampleEnv(dir string) (file string, keys []string) {
	for _, name := range []string{".env.example", ".env.sample", ".env.template", ".env.dist"} {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		keys, _, err = envfile.Parse(f, false)
		f.Close()
		if err == nil {
			return name, keys
		}
	}
	return "", nil
}

func gitEnv(repo, auth string) ([]string, error) {
	env := append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_ALLOW_PROTOCOL=https:http:ssh:git:file",
	)
	if auth == "" {
		return env, nil
	}
	u, err := url.Parse(repo)
	if err != nil || u.Host == "" {
		return nil, errors.New("o token de acesso só funciona com repositórios https://")
	}
	if u.Scheme != "https" {

		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || !(u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())) {
			return nil, errors.New("o token de acesso só funciona com repositórios https://")
		}
	}
	if !strings.Contains(auth, ":") {
		auth = "x-access-token:" + auth
	}
	header := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(auth))

	scope := u.Scheme + "://" + u.Host + "/"
	return append(env,
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http."+scope+".extraHeader", "GIT_CONFIG_VALUE_0="+header,
		"GIT_CONFIG_KEY_1=credential.helper", "GIT_CONFIG_VALUE_1=",
	), nil
}

func clone(ctx context.Context, out io.Writer, repo, branch, dir, auth string) (string, error) {
	env, err := gitEnv(repo, auth)
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	args := []string{"clone", "--depth", "1"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, "--", repo, dir)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git clone: %w", err)
	}
	rev, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse: %w", err)
	}
	return strings.TrimSpace(string(rev)), nil
}

func (d *Deployer) waitHealthy(ctx context.Context, container string, hostPort int) error {
	timeout := d.HealthTimeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	client := &http.Client{
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/", hostPort)
	deadline := time.Now().Add(timeout)
	for {
		if resp, err := client.Get(url); err == nil {
			resp.Body.Close()
			return nil
		}
		if docker.Crashed(ctx, container) {
			return errors.New("o processo do app encerrou logo após iniciar — veja os logs acima (falta alguma variável de ambiente?)")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("o app não respondeu em %s — ele escuta na porta informada (variável PORT)?", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (d *Deployer) Remove(ctx context.Context, name string, deleteVolumes bool) (kept []store.Volume, err error) {
	unlock, ok := d.lock(name)
	if !ok {
		return nil, fmt.Errorf("há um deploy de %q em andamento", name)
	}
	defer unlock()
	app, found := d.Store.Get(name)
	if !found {
		return nil, ErrNotFound
	}
	d.Proxy.Remove(name)
	if app.ContainerID != "" {
		if err := docker.Remove(ctx, app.ContainerID); err != nil && docker.Running(ctx, app.ContainerID) {
			return nil, err
		}
	}
	if app.Image != "" {
		_ = docker.RemoveImage(ctx, app.Image)
	}
	for _, v := range app.Volumes {
		if !deleteVolumes {
			kept = append(kept, v)
		} else if err := docker.VolumeRemove(ctx, v.Name); err != nil {
			return nil, fmt.Errorf("o container foi removido, mas não consegui apagar o volume %s: %w", v.Name, err)
		}
	}
	_ = os.RemoveAll(filepath.Join(d.DataDir, "repos", name))
	_ = os.Remove(filepath.Join(d.DataDir, "build", name+".Dockerfile"))
	return kept, d.Store.Delete(name)
}

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

func (d *Deployer) cleanDomain(domain string) (string, error) {
	raw := strings.TrimSpace(domain)
	domain = strings.TrimSuffix(strings.ToLower(raw), ".")
	if len(domain) > 253 || !domainRe.MatchString(domain) {
		return "", fmt.Errorf("domínio inválido %q: use algo como loja.com.br, sem http://, porta nem caminho", raw)
	}
	if base := strings.ToLower(d.BaseDomain); domain == base || strings.HasSuffix(domain, "."+base) {
		return "", fmt.Errorf("%s fica dentro do domínio base %s, que o minipaas já distribui como <app>.%s", domain, base, base)
	}
	return domain, nil
}

func (d *Deployer) Domains(name string) ([]string, error) {
	app, found := d.Store.Get(name)
	if !found {
		return nil, ErrNotFound
	}
	return app.Domains, nil
}

func (d *Deployer) AddDomain(name, domain string) (string, error) {
	if !ValidName(name) {
		return "", fmt.Errorf("nome de app inválido: %q", name)
	}
	domain, err := d.cleanDomain(domain)
	if err != nil {
		return "", err
	}
	d.domainMu.Lock()
	defer d.domainMu.Unlock()
	for _, other := range d.Store.List() {
		for _, existing := range other.Domains {
			if existing == domain {
				if other.Name == name {
					return "", fmt.Errorf("%s já tem o domínio %s", name, domain)
				}
				return "", fmt.Errorf("o domínio %s já pertence ao app %s", domain, other.Name)
			}
		}
	}
	unlock, ok := d.lock(name)
	if !ok {
		return "", fmt.Errorf("há um deploy de %q em andamento", name)
	}
	defer unlock()
	app, found := d.Store.Get(name)
	if !found {
		app = store.App{Name: name, Status: "new"}
	}
	app.Domains = append(append([]string{}, app.Domains...), domain)
	if err := d.Store.Put(app); err != nil {
		return "", err
	}
	d.Proxy.SetDomains(name, app.Domains)
	return domain, nil
}

func (d *Deployer) RemoveDomain(name, domain string) error {
	domain = proxy.NormalizeHost(domain)
	unlock, ok := d.lock(name)
	if !ok {
		return fmt.Errorf("há um deploy de %q em andamento", name)
	}
	defer unlock()
	app, found := d.Store.Get(name)
	if !found {
		return ErrNotFound
	}
	var kept []string
	for _, existing := range app.Domains {
		if existing != domain {
			kept = append(kept, existing)
		}
	}
	if len(kept) == len(app.Domains) {
		return fmt.Errorf("%s não tem o domínio %s", name, domain)
	}
	app.Domains = kept
	if err := d.Store.Put(app); err != nil {
		return err
	}
	d.Proxy.SetDomains(name, app.Domains)
	return nil
}

func (d *Deployer) Reconcile(ctx context.Context, logf func(string, ...any)) {
	for _, app := range d.Store.List() {
		d.Proxy.SetDomains(app.Name, app.Domains)
		if app.ContainerID == "" {
			continue
		}
		if !docker.Running(ctx, app.ContainerID) {
			if err := docker.Start(ctx, app.ContainerID); err != nil {
				logf("%s: não consegui iniciar o container: %v", app.Name, err)
				app.Status = "stopped"
				_ = d.Store.Put(app)
				continue
			}
		}
		port, err := docker.HostPort(ctx, app.ContainerID, app.Port)
		if err != nil {
			logf("%s: não consegui ler a porta: %v", app.Name, err)
			app.Status = "stopped"
			_ = d.Store.Put(app)
			continue
		}
		app.HostPort = port
		app.Status = "running"
		_ = d.Store.Put(app)
		d.Proxy.Set(app.Name, port)
		logf("%s -> 127.0.0.1:%d", app.Name, port)
	}
}
