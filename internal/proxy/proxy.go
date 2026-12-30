package proxy

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"sync"
)

type Proxy struct {
	domain string

	mu     sync.RWMutex
	routes map[string]*httputil.ReverseProxy
}

func New(domain string) *Proxy {
	return &Proxy{domain: strings.ToLower(domain), routes: map[string]*httputil.ReverseProxy{}}
}

func (p *Proxy) Set(app string, hostPort int) {
	target := &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", hostPort)}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
			pr.Out.Host = pr.In.Host
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, fmt.Sprintf("minipaas: app %q não respondeu: %v", app, err), http.StatusBadGateway)
		},
	}
	p.mu.Lock()
	p.routes[app] = rp
	p.mu.Unlock()
}

func (p *Proxy) Remove(app string) {
	p.mu.Lock()
	delete(p.routes, app)
	p.mu.Unlock()
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)

	app, isSub := strings.CutSuffix(host, "."+p.domain)
	if !isSub {
		p.index(w)
		return
	}
	p.mu.RLock()
	rp := p.routes[app]
	p.mu.RUnlock()
	if rp == nil {
		http.Error(w, fmt.Sprintf("minipaas: nenhum app chamado %q", app), http.StatusNotFound)
		return
	}
	rp.ServeHTTP(w, r)
}

func (p *Proxy) index(w http.ResponseWriter) {
	p.mu.RLock()
	names := make([]string, 0, len(p.routes))
	for n := range p.routes {
		names = append(names, n)
	}
	p.mu.RUnlock()
	sort.Strings(names)
	fmt.Fprintf(w, "minipaas — %d app(s) no ar\n", len(names))
	for _, n := range names {
		fmt.Fprintf(w, "  %s.%s\n", n, p.domain)
	}
}
