package proxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func backend(t *testing.T, body string) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s host=%s", body, r.Host)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port
}

func get(p *Proxy, host string) (int, string) {
	req := httptest.NewRequest("GET", "http://"+host+"/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func TestRouting(t *testing.T) {
	p := New("localhost")
	p.Set("a", backend(t, "app-a"))
	p.Set("b", backend(t, "app-b"))

	if code, body := get(p, "a.localhost:8080"); code != 200 || body != "app-a host=a.localhost:8080" {
		t.Fatalf("a: %d %q", code, body)
	}
	if code, body := get(p, "B.LOCALHOST"); code != 200 || body != "app-b host=B.LOCALHOST" {
		t.Fatalf("b: %d %q", code, body)
	}
	if code, _ := get(p, "nada.localhost"); code != 404 {
		t.Fatalf("app inexistente: %d, quero 404", code)
	}

	p.Set("a", backend(t, "app-a-v2"))
	if _, body := get(p, "a.localhost"); body != "app-a-v2 host=a.localhost" {
		t.Fatalf("depois da troca: %q", body)
	}

	p.Remove("a")
	if code, _ := get(p, "a.localhost"); code != 404 {
		t.Fatalf("depois de remover: %d, quero 404", code)
	}
}

func TestBackendDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	p := New("localhost")
	p.Set("morto", port)
	if code, _ := get(p, "morto.localhost"); code != 502 {
		t.Fatalf("backend fora do ar: %d, quero 502", code)
	}
}
