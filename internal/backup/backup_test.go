package backup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPruneKeepsNewestRuns(t *testing.T) {
	m := &Manager{Dir: t.TempDir()}
	dir := m.dir("loja")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	names := []string{
		"20260101-000000_dados.tgz", "20260101-000000_uploads.tgz",
		"20260102-000000_dados.tgz", "20260102-000000_uploads.tgz",
		"20260103-000000_dados.tgz", "20260103-000000_uploads.tgz",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m.prune("loja", 2)
	files, err := m.List("loja")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("sobraram %d arquivos, quero 4: %+v", len(files), files)
	}
	for _, f := range files {
		if f.Name[:8] == "20260101" {
			t.Fatalf("o backup mais antigo deveria ter sido apagado: %s", f.Name)
		}
	}
	if files[0].Name[:8] != "20260103" {
		t.Fatalf("a lista deveria começar pelo mais recente, veio %s", files[0].Name)
	}
}

func TestTargetDirs(t *testing.T) {
	m := &Manager{Dir: "base"}
	if got := m.dir("db:pg1"); got != filepath.Join("base", "db-pg1") {
		t.Fatalf("got %s", got)
	}
	if got := m.dir("loja"); got != filepath.Join("base", "app-loja") {
		t.Fatalf("got %s", got)
	}
	if got := slug("/app/data"); got != "app-data" {
		t.Fatalf("got %s", got)
	}
}
