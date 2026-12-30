package deploy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func privateGitServer(t *testing.T, user, pass string) (repoURL string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git não instalado")
	}
	backend := filepath.Join(git(t, "", "--exec-path"), "git-http-backend")
	if runtime.GOOS == "windows" {
		backend += ".exe"
	}
	if _, err := os.Stat(backend); err != nil {
		t.Skipf("git-http-backend não encontrado em %s", backend)
	}

	root := t.TempDir()
	work := filepath.Join(root, "work")
	os.MkdirAll(work, 0o755)
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, "index.html"), []byte("<h1>privado</h1>"), 0o644)
	git(t, work, "add", ".")
	git(t, work, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "v1")
	git(t, root, "clone", "-q", "--bare", work, "app.git")

	handler := &cgi.Handler{
		Path: backend,
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != user || p != pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "credenciais necessárias", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/app.git"
}

func TestClonePrivateRepo(t *testing.T) {
	const token = "ghp_tokenDeTesteSuperSecreto"
	repo := privateGitServer(t, "x-access-token", token)
	ctx := context.Background()

	t.Run("sem token falha", func(t *testing.T) {
		var out bytes.Buffer
		if _, err := clone(ctx, &out, repo, "", filepath.Join(t.TempDir(), "src"), ""); err == nil {
			t.Fatal("clonou um repositório privado sem credenciais")
		}
	})

	t.Run("token errado falha", func(t *testing.T) {
		var out bytes.Buffer
		if _, err := clone(ctx, &out, repo, "", filepath.Join(t.TempDir(), "src"), "token-errado"); err == nil {
			t.Fatal("clonou com token errado")
		}
	})

	t.Run("com token clona e não deixa rastro", func(t *testing.T) {
		var out bytes.Buffer
		dir := filepath.Join(t.TempDir(), "src")
		commit, err := clone(ctx, &out, repo, "", dir, token)
		if err != nil {
			t.Fatalf("clone: %v\n%s", err, out.String())
		}
		if commit == "" {
			t.Fatal("commit vazio")
		}
		if _, err := os.Stat(filepath.Join(dir, "index.html")); err != nil {
			t.Fatal("o conteúdo do repositório não veio")
		}

		if strings.Contains(out.String(), token) {
			t.Fatal("o token apareceu na saída do git")
		}
		cfg, _ := os.ReadFile(filepath.Join(dir, ".git", "config"))
		if strings.Contains(string(cfg), token) || strings.Contains(strings.ToLower(string(cfg)), "extraheader") {
			t.Fatalf("o token ficou gravado no .git/config:\n%s", cfg)
		}
	})

	t.Run("usuario:senha explícitos", func(t *testing.T) {
		var out bytes.Buffer
		if _, err := clone(ctx, &out, repo, "", filepath.Join(t.TempDir(), "src"), "x-access-token:"+token); err != nil {
			t.Fatalf("clone: %v\n%s", err, out.String())
		}
	})
}

func TestGitEnvRecusaEnviarTokenEmClaro(t *testing.T) {
	for _, repo := range []string{"http://github.com/u/r.git", "git@github.com:u/r.git", `C:\repos\app`} {
		if _, err := gitEnv(repo, "token"); err == nil {
			t.Errorf("%s: deveria recusar token fora de https", repo)
		}
	}
	if _, err := gitEnv("https://github.com/u/r.git", "token"); err != nil {
		t.Errorf("https: %v", err)
	}

	if _, err := gitEnv(`C:\repos\app`, ""); err != nil {
		t.Errorf("sem token: %v", err)
	}
}

func TestExampleEnv(t *testing.T) {
	dir := t.TempDir()
	if file, _ := exampleEnv(dir); file != "" {
		t.Fatalf("sem arquivo de exemplo, veio %q", file)
	}
	os.WriteFile(filepath.Join(dir, ".env.example"), []byte("# banco\nDATABASE_URL=postgres://exemplo\nJWT_SECRET=\nPORT=8080\n"), 0o644)
	file, keys := exampleEnv(dir)
	if file != ".env.example" || strings.Join(keys, ",") != "DATABASE_URL,JWT_SECRET,PORT" {
		t.Fatalf("file=%q keys=%v", file, keys)
	}
}
