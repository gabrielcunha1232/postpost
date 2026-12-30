package api

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"minipaas/internal/dbs"
	"minipaas/internal/deploy"
)

func (s *Server) dataRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/dbs", s.dbList)
	mux.HandleFunc("POST /api/dbs", s.dbCreate)
	mux.HandleFunc("GET /api/dbs/{name}", s.dbGet)
	mux.HandleFunc("DELETE /api/dbs/{name}", s.dbRemove)
	mux.HandleFunc("POST /api/dbs/{name}/links", s.dbLink)
	mux.HandleFunc("DELETE /api/dbs/{name}/links", s.dbUnlink)
	mux.HandleFunc("GET /api/backups", s.backupList)
	mux.HandleFunc("POST /api/backups", s.backupRun)
	mux.HandleFunc("POST /api/backups/restore", s.backupRestore)
	mux.HandleFunc("GET /api/backups/schedule", s.backupScheduleGet)
	mux.HandleFunc("POST /api/backups/schedule", s.backupScheduleSet)
}

func notFound(err error) bool {
	return errors.Is(err, dbs.ErrNotFound) || errors.Is(err, deploy.ErrNotFound)
}

func (s *Server) dbList(w http.ResponseWriter, r *http.Request) {
	list := s.DBs.List(r.Context())
	if list == nil {
		list = []dbs.Info{}
	}
	writeJSON(w, list)
}

func (s *Server) dbGet(w http.ResponseWriter, r *http.Request) {
	info, err := s.DBs.Get(r.Context(), r.PathValue("name"), r.URL.Query().Get("reveal") == "1")
	switch {
	case notFound(err):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusLocked)
	default:
		writeJSON(w, info)
	}
}

func (s *Server) dbCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Engine string `json:"engine"`
		Name   string `json:"name"`
		Public bool   `json:"public"`
		Port   int    `json:"port"`
	}
	if !decode(w, r, &req) || s.refuseIfLocked(w) {
		return
	}
	ctx, cancel := longCtx(r)
	defer cancel()
	out := newStream(w)
	info, err := s.DBs.Create(ctx, out, req.Engine, req.Name, req.Public, req.Port)
	if err != nil {
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
		return
	}
	fmt.Fprintf(out, "\nConexão a partir dos apps (rede interna):\n  %s\nConexão a partir do servidor (ou por túnel SSH):\n  %s\n", info.InternalURL, info.ExternalURL)
	fmt.Fprintf(out, "\n%sbanco %s (%s) criado; para ligar a um app: minipaas db link <app> %s\n", MarkOK, req.Name, req.Engine, req.Name)
}

func (s *Server) dbRemove(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kept, err := s.DBs.Remove(r.Context(), r.PathValue("name"), q.Get("data") == "1", q.Get("force") == "1")
	switch {
	case notFound(err):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		writeJSON(w, map[string]string{"volume_kept": kept})
	}
}

func (s *Server) dbLink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		App string `json:"app"`
		Var string `json:"var"`
	}
	if !decode(w, r, &req) || s.refuseIfLocked(w) {
		return
	}
	name := r.PathValue("name")
	ctx, cancel := longCtx(r)
	defer cancel()
	out := newStream(w)
	varName, restarted, err := s.DBs.Link(ctx, out, name, req.App, req.Var)
	switch {
	case err != nil:
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
	case restarted:
		fmt.Fprintf(out, "\n%s%s agora recebe %s apontando para o banco %s; app reiniciado\n", MarkOK, req.App, varName, name)
	default:
		fmt.Fprintf(out, "%s%s vai receber %s apontando para o banco %s no próximo deploy\n", MarkOK, req.App, varName, name)
	}
}

func (s *Server) dbUnlink(w http.ResponseWriter, r *http.Request) {
	if s.refuseIfLocked(w) {
		return
	}
	name, app := r.PathValue("name"), r.URL.Query().Get("app")
	ctx, cancel := longCtx(r)
	defer cancel()
	out := newStream(w)
	if err := s.DBs.Unlink(ctx, out, name, app); err != nil {
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
		return
	}
	fmt.Fprintf(out, "\n%s%s desligado do banco %s\n", MarkOK, app, name)
}

func (s *Server) backupList(w http.ResponseWriter, r *http.Request) {
	files, err := s.Backups.List(r.URL.Query().Get("target"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, files)
}

func (s *Server) backupRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Target string `json:"target"`
		Live   bool   `json:"live"`
	}
	if !decode(w, r, &req) {
		return
	}
	ctx, cancel := longCtx(r)
	defer cancel()
	out := newStream(w)
	files, err := s.Backups.Run(ctx, out, req.Target, req.Live)
	if err != nil {
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
		return
	}
	for _, f := range files {
		fmt.Fprintf(out, "  %s  (%s)\n", f.Name, humanSize(f.Size))
	}
	fmt.Fprintf(out, "\n%sbackup de %s concluído\n", MarkOK, req.Target)
}

func (s *Server) backupRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Target string `json:"target"`
		File   string `json:"file"`
	}
	if !decode(w, r, &req) {
		return
	}
	ctx, cancel := longCtx(r)
	defer cancel()
	out := newStream(w)
	if err := s.Backups.Restore(ctx, out, req.Target, req.File); err != nil {
		fmt.Fprintf(out, "\n%s%v\n", MarkError, err)
		return
	}
	fmt.Fprintf(out, "\n%s%s restaurado a partir de %s\n", MarkOK, req.Target, req.File)
}

type ScheduleRequest struct {
	Target string `json:"target"`
	Every  string `json:"every"`
	Keep   int    `json:"keep"`
	Live   bool   `json:"live"`
	Off    bool   `json:"off"`
}

func (s *Server) backupScheduleGet(w http.ResponseWriter, r *http.Request) {
	sched, err := s.Backups.Schedule(r.URL.Query().Get("target"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, sched)
}

func (s *Server) backupScheduleSet(w http.ResponseWriter, r *http.Request) {
	var req ScheduleRequest
	if !decode(w, r, &req) {
		return
	}
	every, err := time.ParseDuration(req.Every)
	if err != nil && !req.Off {
		http.Error(w, "intervalo inválido: use algo como 24h ou 6h", http.StatusBadRequest)
		return
	}
	if err := s.Backups.SetSchedule(req.Target, every, req.Keep, req.Live, req.Off); err != nil {
		code := http.StatusBadRequest
		if notFound(err) {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
