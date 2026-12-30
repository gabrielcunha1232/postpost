package deploy

import (
	"strings"
	"testing"

	"minipaas/internal/store"
)

func TestCleanVolumePath(t *testing.T) {
	ok := map[string]string{"/app/data": "/app/data", " /app/data/ ": "/app/data", "/app//data/./db": "/app/data/db", "/var/lib/x_y.z": "/var/lib/x_y.z"}
	for in, want := range ok {
		if got, err := cleanVolumePath(in); err != nil || got != want {
			t.Errorf("%q: got %q, %v; quero %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "/", "data", "./data", "C:\\dados", "/app/da ta", "/app:/x", "/etc", "/etc/ssl", "/proc/1", "/app/../etc"} {
		if got, err := cleanVolumePath(in); err == nil {
			t.Errorf("%q deveria ser recusado, virou %q", in, got)
		}
	}
}

func TestVolumeName(t *testing.T) {
	a, b := volumeName("app", "/a/b"), volumeName("app", "/a-b")
	if a == b {
		t.Fatalf("caminhos diferentes caíram no mesmo volume: %s", a)
	}
	if a != volumeName("app", "/a/b") {
		t.Fatal("o nome precisa ser determinístico")
	}
	if !strings.HasPrefix(a, "minipaas-app-a-b-") {
		t.Fatalf("nome inesperado: %s", a)
	}
	if n := volumeName("app", "/"+strings.Repeat("x", 200)); len(n) > 60 {
		t.Fatalf("nome longo demais (%d): %s", len(n), n)
	}
}

func TestHasVolume(t *testing.T) {
	vols := []store.Volume{{Name: "v", Path: "/app/data"}}
	if !hasVolume(vols, "/app/data") || !hasVolume(vols, "/app/data/") || hasVolume(vols, "/app") {
		t.Fatal("hasVolume errou")
	}
}
