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

func get(h http.Handler, host string) (int, string) {
	req := httptest.NewRequest("GET", "http://"+host+"/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func TestRouting(t *testing.T) {
	p := New("localhost", false)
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
	if code, _ := get(p, "x.a.localhost"); code != 404 {
		t.Fatalf("subdomínio aninhado: %d, quero 404", code)
	}
	if code, _ := get(p, "localhost:8080"); code != 200 {
		t.Fatalf("índice no domínio base: %d, quero 200", code)
	}
	if code, _ := get(p, "203.0.113.9"); code != 404 {
		t.Fatalf("host desconhecido: %d, quero 404", code)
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

func TestCustomDomains(t *testing.T) {
	p := New("apps.exemplo.com", false)
	p.Set("loja", backend(t, "loja"))
	p.SetDomains("loja", []string{"www.loja.com.br", "Loja.com.br"})

	for _, host := range []string{"loja.apps.exemplo.com", "www.loja.com.br", "loja.com.br", "LOJA.COM.BR.", "loja.com.br:443"} {
		if code, _ := get(p, host); code != 200 {
			t.Errorf("%s: %d, quero 200", host, code)
		}
		if !p.Serves(host) {
			t.Errorf("Serves(%s) = false", host)
		}
	}
	for _, host := range []string{"outra.com.br", "apps.exemplo.com", "nada.apps.exemplo.com", "evil.loja.com.br"} {
		if p.Serves(host) {
			t.Errorf("Serves(%s) = true", host)
		}
	}

	p.SetDomains("loja", []string{"loja.com.br"})
	if p.Serves("www.loja.com.br") {
		t.Error("domínio removido continua servindo")
	}

	p.SetDomains("parado", []string{"parado.com.br"})
	if p.Serves("parado.com.br") {
		t.Error("app sem container não deveria receber certificado nem tráfego")
	}
	if code, _ := get(p, "parado.com.br"); code != 404 {
		t.Errorf("app parado: %d, quero 404", code)
	}

	p.Remove("loja")
	if p.Serves("loja.com.br") {
		t.Error("domínio de app removido continua servindo")
	}
}

func TestRedirectHTTPS(t *testing.T) {
	p := New("apps.exemplo.com", false)
	p.Set("loja", backend(t, "loja"))
	p.SetDomains("loja", []string{"loja.com.br"})

	check := func(h http.Handler, host, wantLocation string) {
		t.Helper()
		req := httptest.NewRequest("GET", "http://"+host+"/a/b?x=1", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if wantLocation == "" {
			if rec.Code == http.StatusPermanentRedirect {
				t.Errorf("%s: não deveria redirecionar", host)
			}
			return
		}
		if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != wantLocation {
			t.Errorf("%s: %d %q, quero 308 %q", host, rec.Code, rec.Header().Get("Location"), wantLocation)
		}
	}
	check(p.RedirectHTTPS("443"), "loja.com.br", "https://loja.com.br/a/b?x=1")
	check(p.RedirectHTTPS("443"), "loja.apps.exemplo.com:80", "https://loja.apps.exemplo.com/a/b?x=1")
	check(p.RedirectHTTPS("8443"), "loja.com.br", "https://loja.com.br:8443/a/b?x=1")
	check(p.RedirectHTTPS("443"), "desconhecido.com", "")
}

func TestForwardedHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	send := func(trust bool) http.Header {
		p := New("localhost", trust)
		p.Set("a", port)
		req := httptest.NewRequest("GET", "http://a.localhost/", nil)
		req.RemoteAddr = "10.0.0.5:1234"
		req.Header.Set("X-Forwarded-For", "198.51.100.7")
		req.Header.Set("X-Forwarded-Proto", "https")
		p.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}

	h := send(false)
	if h.Get("X-Forwarded-For") != "10.0.0.5" || h.Get("X-Forwarded-Proto") != "http" {
		t.Errorf("sem trust: cabeçalhos do cliente deveriam ser descartados, veio %q %q", h.Get("X-Forwarded-For"), h.Get("X-Forwarded-Proto"))
	}
	h = send(true)
	if h.Get("X-Forwarded-For") != "198.51.100.7, 10.0.0.5" || h.Get("X-Forwarded-Proto") != "https" {
		t.Errorf("com trust: veio %q %q", h.Get("X-Forwarded-For"), h.Get("X-Forwarded-Proto"))
	}
}

func TestBackendDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	p := New("localhost", false)
	p.Set("morto", port)
	if code, _ := get(p, "morto.localhost"); code != 502 {
		t.Fatalf("backend fora do ar: %d, quero 502", code)
	}
}
