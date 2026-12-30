package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"sort"
	"strconv"
	"time"

	"minipaas/internal/backup"
	"minipaas/internal/dbs"
	"minipaas/internal/deploy"
	"minipaas/internal/docker"
	"minipaas/internal/rotate"
	"minipaas/internal/secrets"
	"minipaas/internal/store"
	"minipaas/internal/users"
)

const (
	MarkOK    = "##minipaas:ok "
	MarkError = "##minipaas:error "
)

type Server struct {
	Store      *store.Store
	Deployer   *deploy.Deployer
	Secrets    *secrets.Box
	Token      string
	AppURL     func(name string) string
	DomainURL  func(domain string) string
	AppForHost func(host string) string
	OwnPorts   map[int]string
	DBs        *dbs.Manager
	Backups    *backup.Manager
	Users      *users.Manager
	Rotator    *rotate.Rotator

	LockFile string
	OnUnlock func()
}

type AppView struct {
	store.App
	URL          string `json:"url"`
	HasToken     bool   `json:"has_git_token"`
	HasWebhook   bool   `json:"has_webhook"`
	HasDeployKey bool   `json:"has_deploy_key"`
}

type EnvVar struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type EnvChange struct {
	Set   map[string]string `json:"set"`
	Unset []string          `json:"unset"`
}

type Status struct {
	Locked      bool `json:"locked"`
	LockMode    bool `json:"lock_mode"`
	Initialized bool `json:"initialized"`
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("POST /api/unlock", s.unlock)
	mux.HandleFunc("GET /api/apps", s.list)
	mux.HandleFunc("GET /api/apps/{name}", s.get)
	mux.HandleFunc("POST /api/apps/{name}/deploy", s.deploy)
	mux.HandleFunc("GET /api/apps/{name}/env", s.envList)
	mux.HandleFunc("POST /api/apps/{name}/env", s.envChange)
	mux.HandleFunc("POST /api/apps/{name}/git-auth", s.gitAuthSet)
	mux.HandleFunc("DELETE /api/apps/{name}/git-auth", s.gitAuthRemove)
	mux.HandleFunc("GET /api/apps/{name}/domains", s.domainList)
	mux.HandleFunc("POST /api/apps/{name}/domains", s.domainAdd)
	mux.HandleFunc("DELETE /api/apps/{name}/domains", s.domainRemove)
	mux.HandleFunc("GET /api/apps/{name}/volumes", s.volumeList)
	mux.HandleFunc("POST /api/apps/{name}/volumes", s.volumeAdd)
	mux.HandleFunc("DELETE /api/apps/{name}/volumes", s.volumeRemove)
	mux.HandleFunc("GET /api/apps/{name}/logs", s.logs)
	mux.HandleFunc("DELETE /api/apps/{name}", s.remove)
	s.extraRoutes(mux)
	s.dataRoutes(mux)
	s.adminRoutes(mux)
	return s.guard(mux)
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "requisições de navegador não são aceitas", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
				http.Error(w, "Content-Type deve ser application/json", http.StatusUnsupportedMediaType)
				return
			}
		}
		id, ok := s.identify(r)
		if !ok {
			http.Error(w, "token ausente ou inválido (MINIPAAS_TOKEN)", http.StatusUnauthorized)
			return
		}
		if need := requiredRole(r); users.Rank(id.Role) < users.Rank(need) {
			http.Error(w, fmt.Sprintf("o papel %s de %s não permite esta operação: precisa de %s", id.Role, id.Name, need), http.StatusForbidden)
			return
		}
		r = withIdentity(r, id)

		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) view(a store.App) AppView {
	hasToken, hasHook, hasKey := a.GitAuthEnc != "", a.WebhookEnc != "", a.DeployKeyEnc != ""
	a.EnvEnc, a.LegacyEnv, a.GitAuthEnc, a.WebhookEnc, a.DeployKeyEnc = "", nil, "", "", ""
	return AppView{App: a, URL: s.AppURL(a.Name), HasToken: hasToken, HasWebhook: hasHook, HasDeployKey: hasKey}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		http.Error(w, "JSON inválido: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) refuseIfLocked(w http.ResponseWriter) bool {
	if s.Secrets.Locked() {
		http.Error(w, secrets.ErrLocked.Error(), http.StatusLocked)
		return true
	}
	return false
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, Status{
		Locked:      s.Secrets.Locked(),
		LockMode:    s.LockFile != "",
		Initialized: s.LockFile != "" && secrets.Initialized(s.LockFile),
	})
}

func (s *Server) unlock(w http.ResponseWriter, r *http.Request) {
	if s.LockFile == "" {
		http.Error(w, "este servidor usa arquivo de chave; não há o que destravar", http.StatusConflict)
		return
	}
	var req struct {
		Passphrase string `json:"passphrase"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := s.Secrets.Unlock(s.LockFile, req.Passphrase); err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, secrets.ErrWrongPassphrase) {
			code = http.StatusForbidden
			time.Sleep(time.Second)
		}
		http.Error(w, err.Error(), code)
		return
	}
	if s.OnUnlock != nil {
		s.OnUnlock()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	apps := s.Store.List()
	out := make([]AppView, len(apps))
	for i, a := range apps {
		out[i] = s.view(a)
	}
	writeJSON(w, out)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	a, ok := s.Store.Get(r.PathValue("name"))
	if !ok {
		http.Error(w, "app não encontrado", http.StatusNotFound)
		return
	}
	writeJSON(w, s.view(a))
}

type stream struct {
	w http.ResponseWriter
	f http.Flusher
}

func (s stream) Write(p []byte) (int, error) {
	if _, err := s.w.Write(p); err == nil && s.f != nil {
		s.f.Flush()
	}
	return len(p), nil
}

func newStream(w http.ResponseWriter) stream {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	f, _ := w.(http.Flusher)
	return stream{w: w, f: f}
}

func longCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Minute)
}

func (s *Server) deploy(w http.ResponseWriter, r *http.Request) {
	var req deploy.Request
	if !decode(w, r, &req) {
		return
	}
	req.Name = r.PathValue("name")
	if !deploy.ValidName(req.Name) {
		http.Error(w, "nome de app inválido", http.StatusBadRequest)
		return
	}
	if s.refuseIfLocked(w) {
		return
	}
	ctx, cancel := longCtx(r)
	defer cancel()

	var out io.Writer = newStream(w)
	if f := s.openDeployLog(req.Name); f != nil {
		defer f.Close()
		out = io.MultiWriter(out, f)
	}
	if err := s.Deployer.Deploy(ctx, out, req); err != nil {
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
		return
	}
	fmt.Fprintf(out, "\n%s%s no ar em %s\n", MarkOK, req.Name, s.AppURL(req.Name))
}

func mask(v string) string {
	if r := []rune(v); len(r) >= 8 {
		return "••••" + string(r[len(r)-2:])
	}
	return "••••"
}

func (s *Server) envList(w http.ResponseWriter, r *http.Request) {
	if s.refuseIfLocked(w) {
		return
	}
	env, err := s.Deployer.Env(r.PathValue("name"))
	if errors.Is(err, deploy.ErrNotFound) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	reveal := r.URL.Query().Get("reveal") == "1"
	vars := make([]EnvVar, 0, len(env))
	for k, v := range env {
		if !reveal {
			v = mask(v)
		}
		vars = append(vars, EnvVar{Key: k, Value: v})
	}
	sort.Slice(vars, func(i, j int) bool { return vars[i].Key < vars[j].Key })
	writeJSON(w, vars)
}

func (s *Server) envChange(w http.ResponseWriter, r *http.Request) {
	var req EnvChange
	if !decode(w, r, &req) {
		return
	}
	name := r.PathValue("name")
	if !deploy.ValidName(name) {
		http.Error(w, "nome de app inválido", http.StatusBadRequest)
		return
	}
	if s.refuseIfLocked(w) {
		return
	}
	ctx, cancel := longCtx(r)
	defer cancel()

	out := newStream(w)
	restarted, err := s.Deployer.SetEnv(ctx, out, name, req.Set, req.Unset)
	switch {
	case err != nil:
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
	case restarted:
		fmt.Fprintf(out, "\n%svariáveis aplicadas; %s reiniciado em %s\n", MarkOK, name, s.AppURL(name))
	default:
		fmt.Fprintf(out, "%svariáveis guardadas; passam a valer no próximo deploy de %s\n", MarkOK, name)
	}
}

func (s *Server) gitAuthSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Token == "" {
		http.Error(w, "token vazio", http.StatusBadRequest)
		return
	}
	s.gitAuth(w, r.PathValue("name"), req.Token)
}

func (s *Server) gitAuthRemove(w http.ResponseWriter, r *http.Request) {
	s.gitAuth(w, r.PathValue("name"), "")
}

func (s *Server) gitAuth(w http.ResponseWriter, name, token string) {
	if s.refuseIfLocked(w) {
		return
	}
	err := s.Deployer.SetGitAuth(name, token)
	switch {
	case errors.Is(err, deploy.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	a, ok := s.Store.Get(r.PathValue("name"))
	if !ok || a.ContainerID == "" {
		http.Error(w, "app não encontrado ou sem container", http.StatusNotFound)
		return
	}
	tail, err := strconv.Atoi(r.URL.Query().Get("tail"))
	if err != nil || tail < 0 {
		tail = 100
	}
	follow := r.URL.Query().Get("follow") == "1"

	container, err := replicaContainer(a, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_ = docker.Logs(r.Context(), newStream(w), container, tail, follow)
}

type RemoveResult struct {
	VolumesKept []store.Volume `json:"volumes_kept"`
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	kept, err := s.Deployer.Remove(r.Context(), r.PathValue("name"), r.URL.Query().Get("volumes") == "1")
	switch {
	case errors.Is(err, deploy.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		writeJSON(w, RemoveResult{VolumesKept: kept})
	}
}

type DomainResult struct {
	Domain   string   `json:"domain"`
	URL      string   `json:"url"`
	Resolves []string `json:"resolves"`
}

func (s *Server) domainList(w http.ResponseWriter, r *http.Request) {
	domains, err := s.Deployer.Domains(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if domains == nil {
		domains = []string{}
	}
	writeJSON(w, domains)
}

func (s *Server) domainAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Domain string `json:"domain"`
	}
	if !decode(w, r, &req) {
		return
	}
	domain, err := s.Deployer.AddDomain(r.PathValue("name"), req.Domain)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	addrs, _ := net.DefaultResolver.LookupHost(ctx, domain)
	if addrs == nil {
		addrs = []string{}
	}
	writeJSON(w, DomainResult{Domain: domain, URL: s.DomainURL(domain), Resolves: addrs})
}

func (s *Server) domainRemove(w http.ResponseWriter, r *http.Request) {
	err := s.Deployer.RemoveDomain(r.PathValue("name"), r.URL.Query().Get("domain"))
	switch {
	case errors.Is(err, deploy.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) volumeList(w http.ResponseWriter, r *http.Request) {
	vols, err := s.Deployer.Volumes(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if vols == nil {
		vols = []store.Volume{}
	}
	writeJSON(w, vols)
}

func (s *Server) volumeAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if !decode(w, r, &req) || s.refuseIfLocked(w) {
		return
	}
	name := r.PathValue("name")
	ctx, cancel := longCtx(r)
	defer cancel()

	out := newStream(w)
	vol, restarted, err := s.Deployer.AddVolume(ctx, out, name, req.Path)
	switch {
	case err != nil:
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
	case restarted:
		fmt.Fprintf(out, "\n%s%s agora persiste %s (volume %s); app reiniciado\n", MarkOK, name, vol.Path, vol.Name)
	default:
		fmt.Fprintf(out, "%svolume em %s guardado (%s); passa a valer no próximo deploy de %s\n", MarkOK, vol.Path, vol.Name, name)
	}
}

func (s *Server) volumeRemove(w http.ResponseWriter, r *http.Request) {
	if s.refuseIfLocked(w) {
		return
	}
	name := r.PathValue("name")
	deleteData := r.URL.Query().Get("delete") == "1"
	ctx, cancel := longCtx(r)
	defer cancel()

	out := newStream(w)
	vol, _, err := s.Deployer.RemoveVolume(ctx, out, name, r.URL.Query().Get("path"), deleteData)
	switch {
	case err != nil:
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
	case deleteData:
		fmt.Fprintf(out, "\n%svolume de %s removido e os dados APAGADOS (%s)\n", MarkOK, vol.Path, vol.Name)
	default:
		fmt.Fprintf(out, "\n%svolume de %s desligado do app; os dados continuam no volume %s do Docker\n", MarkOK, vol.Path, vol.Name)
	}
}
