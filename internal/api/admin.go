package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"minipaas/internal/deploy"
	"minipaas/internal/users"
)

type Identity struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type identityKey struct{}

func (s *Server) adminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/whoami", s.whoami)
	mux.HandleFunc("GET /api/users", s.userList)
	mux.HandleFunc("POST /api/users", s.userAdd)
	mux.HandleFunc("DELETE /api/users/{name}", s.userRemove)
	mux.HandleFunc("GET /api/rotate-key", s.rotateInfo)
	mux.HandleFunc("POST /api/rotate-key", s.rotateKey)
	mux.HandleFunc("GET /api/apps/{name}/deploy-key", s.deployKeyGet)
	mux.HandleFunc("POST /api/apps/{name}/deploy-key", s.deployKeyCreate)
	mux.HandleFunc("DELETE /api/apps/{name}/deploy-key", s.deployKeyRemove)
}

func (s *Server) identify(r *http.Request) (Identity, bool) {
	got, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if hasBearer {
		if s.Token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) == 1 {
			return Identity{Name: "root", Role: users.Admin}, true
		}
		if s.Users != nil {
			if u, ok := s.Users.Find(got); ok {
				return Identity{Name: u.Name, Role: u.Role}, true
			}
		}
	}
	if s.Token == "" && (s.Users == nil || !s.Users.Any()) {
		return Identity{Name: "local", Role: users.Admin}, true
	}
	return Identity{}, false
}

func requiredRole(r *http.Request) string {
	p := r.URL.Path
	switch {
	case p == "/api/status" || p == "/api/unlock" || p == "/api/whoami":
		return users.Viewer
	case strings.HasPrefix(p, "/api/users") || p == "/api/rotate-key":
		return users.Admin
	case r.Method == http.MethodGet:
		if r.URL.Query().Get("reveal") != "" {
			return users.Admin
		}
		return users.Viewer
	case r.Method == http.MethodPost:
		if p == "/api/backups" {
			return users.Deployer
		}
		if strings.HasPrefix(p, "/api/apps/") {
			for _, suffix := range []string{"/deploy", "/rollback", "/scale", "/limits", "/env"} {
				if strings.HasSuffix(p, suffix) {
					return users.Deployer
				}
			}
		}
	}
	return users.Admin
}

func withIdentity(r *http.Request, id Identity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
}

func (s *Server) whoami(w http.ResponseWriter, r *http.Request) {
	id, _ := r.Context().Value(identityKey{}).(Identity)
	writeJSON(w, id)
}

func (s *Server) userList(w http.ResponseWriter, r *http.Request) {
	list := s.Users.List()
	if list == nil {
		list = []users.User{}
	}
	writeJSON(w, list)
}

func (s *Server) userAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		Role string `json:"role"`
	}
	if !decode(w, r, &req) {
		return
	}
	token, err := s.Users.Add(req.Name, req.Role, s.Token != "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"name": req.Name, "role": req.Role, "token": token})
}

func (s *Server) userRemove(w http.ResponseWriter, r *http.Request) {
	err := s.Users.Remove(r.PathValue("name"), s.Token != "")
	switch {
	case errors.Is(err, users.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

type RotateInfo struct {
	Mode    string `json:"mode"`
	Pending bool   `json:"pending"`
}

func (s *Server) rotateInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, RotateInfo{Mode: s.Rotator.Mode, Pending: s.Rotator.Pending()})
}

func (s *Server) rotateKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if !decode(w, r, &req) {
		return
	}
	wasLocked := s.Secrets.Locked()
	if wasLocked && !s.Rotator.Pending() {
		s.refuseIfLocked(w)
		return
	}
	n, err := s.Rotator.Rotate(req.Old, req.New)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if wasLocked && s.OnUnlock != nil {
		s.OnUnlock()
	}
	writeJSON(w, map[string]int{"resealed": n})
}

func (s *Server) deployKeyGet(w http.ResponseWriter, r *http.Request) {
	a, ok := s.Store.Get(r.PathValue("name"))
	if !ok || a.DeployKeyPub == "" {
		http.Error(w, "este app não tem deploy key", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]string{"public_key": a.DeployKeyPub})
}

func (s *Server) deployKeyCreate(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !decode(w, r, &req) || s.refuseIfLocked(w) {
		return
	}
	pub, err := s.Deployer.GenerateDeployKey(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"public_key": pub})
}

func (s *Server) deployKeyRemove(w http.ResponseWriter, r *http.Request) {
	err := s.Deployer.RemoveDeployKey(r.PathValue("name"))
	switch {
	case errors.Is(err, deploy.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
