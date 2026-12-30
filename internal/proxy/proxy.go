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
	"sync/atomic"
)

type Proxy struct {
	domain     string
	trustProxy bool

	HookPath string
	Hook     http.Handler

	mu      sync.RWMutex
	routes  map[string]*httputil.ReverseProxy
	domains map[string]string
}

func (p *Proxy) AppFor(host string) string {
	app, _ := p.lookup(host)
	return app
}

func New(domain string, trustProxy bool) *Proxy {
	return &Proxy{
		domain:     strings.ToLower(domain),
		trustProxy: trustProxy,
		routes:     map[string]*httputil.ReverseProxy{},
		domains:    map[string]string{},
	}
}

func (p *Proxy) Set(app string, hostPorts ...int) {
	if len(hostPorts) == 0 {
		return
	}
	targets := make([]*url.URL, len(hostPorts))
	for i, port := range hostPorts {
		targets[i] = &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)}
	}
	var next atomic.Uint64
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targets[next.Add(1)%uint64(len(targets))])
			if p.trustProxy {
				pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			}
			pr.SetXForwarded()
			if p.trustProxy {
				for _, h := range []string{"X-Forwarded-Proto", "X-Forwarded-Host"} {
					if v := pr.In.Header.Get(h); v != "" {
						pr.Out.Header.Set(h, v)
					}
				}
			}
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

func (p *Proxy) SetDomains(app string, domains []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for host, owner := range p.domains {
		if owner == app {
			delete(p.domains, host)
		}
	}
	for _, d := range domains {
		p.domains[NormalizeHost(d)] = app
	}
}

func (p *Proxy) Remove(app string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.routes, app)
	for host, owner := range p.domains {
		if owner == app {
			delete(p.domains, host)
		}
	}
}

func NormalizeHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func (p *Proxy) lookup(host string) (app string, rp *httputil.ReverseProxy) {
	host = NormalizeHost(host)
	p.mu.RLock()
	defer p.mu.RUnlock()
	app, ok := p.domains[host]
	if !ok {
		if app, ok = strings.CutSuffix(host, "."+p.domain); !ok || strings.Contains(app, ".") {
			return "", nil
		}
	}
	return app, p.routes[app]
}

func (p *Proxy) Serves(host string) bool {
	_, rp := p.lookup(host)
	return rp != nil
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	app, rp := p.lookup(r.Host)
	switch {
	case p.Hook != nil && app != "" && r.URL.Path == p.HookPath:
		p.Hook.ServeHTTP(w, r)
	case rp != nil:
		rp.ServeHTTP(w, r)
	case app != "":
		http.Error(w, fmt.Sprintf("minipaas: o app %q não está no ar", app), http.StatusNotFound)
	case NormalizeHost(r.Host) == p.domain:
		p.index(w)
	default:
		http.Error(w, "minipaas: nenhum app responde por este endereço", http.StatusNotFound)
	}
}

func (p *Proxy) RedirectHTTPS(httpsPort string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !p.Serves(r.Host) {
			p.ServeHTTP(w, r)
			return
		}
		host := NormalizeHost(r.Host)
		if httpsPort != "" && httpsPort != "443" {
			host = net.JoinHostPort(host, httpsPort)
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusPermanentRedirect)
	})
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
