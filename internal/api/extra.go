package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"minipaas/internal/deploy"
	"minipaas/internal/docker"
	"minipaas/internal/ports"
	"minipaas/internal/secrets"
	"minipaas/internal/store"
)

const HookPath = "/.minipaas/hook"

func (s *Server) extraRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/ports", s.portList)
	mux.HandleFunc("GET /api/apps/{name}/releases", s.releaseList)
	mux.HandleFunc("POST /api/apps/{name}/rollback", s.rollback)
	mux.HandleFunc("GET /api/apps/{name}/limits", s.limitsGet)
	mux.HandleFunc("POST /api/apps/{name}/limits", s.limitsSet)
	mux.HandleFunc("POST /api/apps/{name}/scale", s.scale)
	mux.HandleFunc("POST /api/apps/{name}/webhook", s.webhookEnable)
	mux.HandleFunc("DELETE /api/apps/{name}/webhook", s.webhookDisable)
	mux.HandleFunc("GET /api/apps/{name}/deploy-log", s.deployLog)
}

func (s *Server) openDeployLog(name string) io.WriteCloser {
	path := s.Deployer.DeployLogPath(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil
	}
	fmt.Fprintf(f, "deploy iniciado em %s\n", time.Now().Format("02/01/2006 15:04:05"))
	return f
}

func (s *Server) deployLog(w http.ResponseWriter, r *http.Request) {
	b, err := os.ReadFile(s.Deployer.DeployLogPath(r.PathValue("name")))
	if err != nil {
		http.Error(w, "este app ainda não tem log de deploy guardado", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(b)
}

type PortRow struct {
	Port    int    `json:"port"`
	Address string `json:"address"`
	Scope   string `json:"scope"`
	Owner   string `json:"owner"`
}

func (s *Server) portList(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	containerOf := map[int]string{}
	published, _ := docker.PublishedPorts(ctx)
	for _, p := range published {
		containerOf[p.HostPort] = fmt.Sprintf("container %s (porta %s)", p.Container, p.Target)
	}
	owner := func(port int, fallback string) string {
		if o, ok := s.OwnPorts[port]; ok {
			return o
		}
		if o, ok := containerOf[port]; ok {
			return o
		}
		return fallback
	}

	seen := map[int]bool{}
	rows := []PortRow{}
	listeners, scanErr := ports.Listening(ctx)
	for _, l := range listeners {
		seen[l.Port] = true
		rows = append(rows, PortRow{Port: l.Port, Address: l.Address, Scope: ports.Scope(l.Address), Owner: owner(l.Port, l.Process)})
	}
	for _, p := range published {
		if !seen[p.HostPort] {
			seen[p.HostPort] = true
			rows = append(rows, PortRow{Port: p.HostPort, Address: p.Address, Scope: ports.Scope(p.Address), Owner: owner(p.HostPort, "")})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Port < rows[j].Port })
	if scanErr != nil {
		w.Header().Set("X-Minipaas-Warning", "não consegui listar as portas do sistema; mostrando só as do Docker")
	}
	writeJSON(w, rows)
}

type ReleaseView struct {
	store.Release
	Current bool `json:"current"`
}

func (s *Server) releaseList(w http.ResponseWriter, r *http.Request) {
	list, current, err := s.Deployer.Releases(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	out := make([]ReleaseView, len(list))
	for i, rel := range list {
		out[i] = ReleaseView{Release: rel, Current: rel.Image == current}
	}
	writeJSON(w, out)
}

func (s *Server) rollback(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version int `json:"version"`
	}
	if !decode(w, r, &req) || s.refuseIfLocked(w) {
		return
	}
	name := r.PathValue("name")
	ctx, cancel := longCtx(r)
	defer cancel()
	out := newStream(w)
	target, err := s.Deployer.Rollback(ctx, out, name, req.Version)
	if err != nil {
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
		return
	}
	fmt.Fprintf(out, "\n%s%s voltou para a versão v%d (commit %s)\n", MarkOK, name, target.Version, target.Commit)
}

type Limits struct {
	Memory   *string `json:"memory,omitempty"`
	CPUs     *string `json:"cpus,omitempty"`
	Replicas int     `json:"replicas,omitempty"`
}

func (s *Server) limitsGet(w http.ResponseWriter, r *http.Request) {
	a, ok := s.Store.Get(r.PathValue("name"))
	if !ok {
		http.Error(w, "app não encontrado", http.StatusNotFound)
		return
	}
	replicas := a.Replicas
	if replicas < 1 {
		replicas = 1
	}
	writeJSON(w, Limits{Memory: &a.Memory, CPUs: &a.CPUs, Replicas: replicas})
}

func (s *Server) limitsSet(w http.ResponseWriter, r *http.Request) {
	var req Limits
	if !decode(w, r, &req) || s.refuseIfLocked(w) {
		return
	}
	name := r.PathValue("name")
	ctx, cancel := longCtx(r)
	defer cancel()
	out := newStream(w)
	restarted, err := s.Deployer.SetLimits(ctx, out, name, req.Memory, req.CPUs)
	s.finishReconfigure(out, name, "limites", restarted, err)
}

func (s *Server) scale(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Replicas int `json:"replicas"`
	}
	if !decode(w, r, &req) || s.refuseIfLocked(w) {
		return
	}
	name := r.PathValue("name")
	ctx, cancel := longCtx(r)
	defer cancel()
	out := newStream(w)
	restarted, err := s.Deployer.Scale(ctx, out, name, req.Replicas)
	s.finishReconfigure(out, name, fmt.Sprintf("%d réplica(s)", req.Replicas), restarted, err)
}

func (s *Server) finishReconfigure(out io.Writer, name, what string, restarted bool, err error) {
	switch {
	case err != nil:
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
	case restarted:
		fmt.Fprintf(out, "\n%s%s aplicado(s); %s reiniciado\n", MarkOK, what, name)
	default:
		fmt.Fprintf(out, "%s%s guardado(s); passam a valer no próximo deploy de %s\n", MarkOK, what, name)
	}
}

type WebhookInfo struct {
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

func (s *Server) webhookEnable(w http.ResponseWriter, r *http.Request) {
	if s.refuseIfLocked(w) {
		return
	}
	name := r.PathValue("name")
	secret, err := s.Deployer.EnableWebhook(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, WebhookInfo{URL: s.AppURL(name) + HookPath, Secret: secret})
}

func (s *Server) webhookDisable(w http.ResponseWriter, r *http.Request) {
	if err := s.Deployer.DisableWebhook(r.PathValue("name")); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) Webhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	name := s.AppForHost(r.Host)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 10<<20))
	if err != nil {
		http.Error(w, "corpo grande demais", http.StatusRequestEntityTooLarge)
		return
	}
	secret, app, err := s.Deployer.WebhookSecret(name)
	if errors.Is(err, secrets.ErrLocked) {
		http.Error(w, "servidor travado", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		http.Error(w, "webhook não habilitado", http.StatusNotFound)
		return
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(r.Header.Get("X-Hub-Signature-256"))) {
		http.Error(w, "assinatura inválida", http.StatusUnauthorized)
		return
	}
	switch r.Header.Get("X-GitHub-Event") {
	case "ping":
		fmt.Fprintln(w, "pong")
		return
	case "push":
	default:
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintln(w, "evento ignorado: só push dispara deploy")
		return
	}
	var push struct {
		Ref        string `json:"ref"`
		Deleted    bool   `json:"deleted"`
		Repository struct {
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &push); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	branch := app.Branch
	if branch == "" {
		branch = push.Repository.DefaultBranch
	}
	w.WriteHeader(http.StatusAccepted)
	if push.Deleted || push.Ref != "refs/heads/"+branch {
		fmt.Fprintf(w, "push em %s ignorado: este app acompanha a branch %s\n", strings.TrimPrefix(push.Ref, "refs/heads/"), branch)
		return
	}
	go s.backgroundDeploy(name)
	fmt.Fprintln(w, "deploy iniciado")
}

func (s *Server) backgroundDeploy(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	var out io.Writer = io.Discard
	if f := s.openDeployLog(name); f != nil {
		defer f.Close()
		out = f
	}
	log.Printf("webhook: deploy de %s iniciado", name)
	if err := s.Deployer.Deploy(ctx, out, deploy.Request{Name: name}); err != nil {
		fmt.Fprintf(out, "\ndeploy falhou: %v\n", err)
		log.Printf("webhook: deploy de %s falhou: %v", name, err)
		return
	}
	fmt.Fprintf(out, "\n%s no ar em %s\n", name, s.AppURL(name))
	log.Printf("webhook: deploy de %s concluído", name)
}

func replicaContainer(a store.App, r *http.Request) (string, error) {
	n, _ := strconv.Atoi(r.URL.Query().Get("replica"))
	if n <= 1 {
		return a.ContainerID, nil
	}
	if n-2 >= len(a.Extra) {
		return "", fmt.Errorf("%s tem %d réplica(s)", a.Name, len(a.Extra)+1)
	}
	return a.Extra[n-2].ID, nil
}
