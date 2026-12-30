package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"minipaas/internal/api"
	"minipaas/internal/backup"
	"minipaas/internal/dbs"
	"minipaas/internal/deploy"
	"minipaas/internal/docker"
	"minipaas/internal/proxy"
	"minipaas/internal/rotate"
	"minipaas/internal/secrets"
	"minipaas/internal/store"
	"minipaas/internal/users"
)

func defaultDataDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".minipaas")
	}
	return "data"
}

func defaultKeyFile() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "minipaas", "master.key")
	}
	return "master.key"
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func runServer(args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	apiAddr := fs.String("api", "127.0.0.1:8081", "endereço da API de controle")
	proxyAddr := fs.String("proxy", "127.0.0.1:8080", "endereço do proxy que recebe o tráfego dos apps")
	domain := fs.String("domain", "localhost", "domínio base: cada app responde em <nome>.<domínio>")
	dataDir := fs.String("data", defaultDataDir(), "diretório de estado (repos clonados, apps.json)")
	keyFile := fs.String("key-file", defaultKeyFile(), "arquivo da chave mestra que cifra as variáveis de ambiente")
	locked := fs.Bool("locked", false, "modo travado: sem chave em disco; destrave com \"minipaas unlock\" a cada início")
	httpsAddr := fs.String("https", "", "endereço HTTPS dos apps (ex.: :443); liga certificados automáticos Let's Encrypt")
	acmeEmail := fs.String("acme-email", "", "e-mail de contato da conta Let's Encrypt (avisos de expiração)")
	acmeStaging := fs.Bool("acme-staging", false, "usa o ambiente de testes do Let's Encrypt (sem limite de emissão, certificado não confiável)")
	trustProxy := fs.Bool("trust-proxy", false, "confia nos cabeçalhos X-Forwarded-* recebidos; use só atrás de nginx, Caddy ou túnel")
	tlsCert := fs.String("tls-cert", "", "certificado TLS da API (PEM)")
	tlsKey := fs.String("tls-key", "", "chave privada TLS da API (PEM)")
	fs.Parse(args)

	logf := func(f string, a ...any) { log.Printf(f, a...) }

	token := os.Getenv("MINIPAAS_TOKEN")
	useTLS := *tlsCert != "" || *tlsKey != ""
	if useTLS && (*tlsCert == "" || *tlsKey == "") {
		return errors.New("informe -tls-cert e -tls-key juntos")
	}
	if !isLoopback(*apiAddr) {
		if len(token) < 24 {
			return errors.New("API fora do loopback exige MINIPAAS_TOKEN com pelo menos 24 caracteres")
		}
		if !useTLS {
			log.Print("AVISO: API exposta na rede SEM TLS — token e segredos trafegam em claro. Use -tls-cert/-tls-key ou mantenha em 127.0.0.1 e acesse por túnel SSH.")
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := docker.Ping(ctx); err != nil {
		return fmt.Errorf("o Docker não está acessível — ele está rodando? (%w)", err)
	}
	st, err := store.Open(filepath.Join(*dataDir, "apps.json"))
	if err != nil {
		return fmt.Errorf("abrindo o estado: %w", err)
	}

	box := &secrets.Box{}
	keyMode := rotate.ModeFile
	lockPath := filepath.Join(*dataDir, "lock.json")
	apiLockFile := ""
	switch {
	case *locked:
		apiLockFile = lockPath
		keyMode = rotate.ModeLocked
		log.Print(`modo travado: deploys e variáveis ficam bloqueados até "minipaas unlock" (os apps no ar seguem atendendo)`)
	case secrets.Initialized(lockPath):
		return fmt.Errorf("os dados em %s foram cifrados no modo travado; inicie com -locked", *dataDir)
	case os.Getenv("MINIPAAS_MASTER_KEY") != "":
		key, err := secrets.DecodeKey(os.Getenv("MINIPAAS_MASTER_KEY"))
		if err != nil {
			return fmt.Errorf("MINIPAAS_MASTER_KEY: %w", err)
		}
		if err := box.SetKey(key); err != nil {
			return err
		}
		keyMode = rotate.ModeEnv
		log.Print("chave mestra: variável MINIPAAS_MASTER_KEY")
	default:
		key, created, err := secrets.LoadOrCreateKey(*keyFile)
		if err != nil {
			return fmt.Errorf("chave mestra em %s: %w", *keyFile, err)
		}
		if err := box.SetKey(key); err != nil {
			return err
		}
		if created {
			log.Printf("chave mestra CRIADA em %s — guarde uma cópia em local seguro: sem ela as variáveis salvas não abrem", *keyFile)
		} else {
			log.Printf("chave mestra: %s", *keyFile)
		}
	}

	const network = "minipaas"
	if err := docker.NetworkEnsure(ctx, network); err != nil {
		return fmt.Errorf("criando a rede interna do Docker: %w", err)
	}
	px := proxy.New(*domain, *trustProxy)
	dp := &deploy.Deployer{Store: st, Proxy: px, Secrets: box, DataDir: *dataDir, BaseDomain: *domain, Network: network}
	dp.MigrateLegacy(logf)

	dp.Reconcile(ctx, func(f string, a ...any) { log.Printf("reconcile: "+f, a...) })

	_, proxyPort, err := net.SplitHostPort(*proxyAddr)
	if err != nil {
		return fmt.Errorf("endereço do proxy inválido: %w", err)
	}
	publicScheme, publicPort := "http", proxyPort
	if *httpsAddr != "" {
		publicScheme = "https"
		if _, publicPort, err = net.SplitHostPort(*httpsAddr); err != nil {
			return fmt.Errorf("endereço HTTPS inválido: %w", err)
		}
	}
	hostURL := func(host string) string {
		if (publicScheme == "http" && publicPort == "80") || (publicScheme == "https" && publicPort == "443") {
			return publicScheme + "://" + host
		}
		return publicScheme + "://" + net.JoinHostPort(host, publicPort)
	}
	appURL := func(name string) string {
		if app, ok := st.Get(name); ok && len(app.Domains) > 0 {
			return hostURL(app.Domains[0])
		}
		return hostURL(name + "." + *domain)
	}
	dbTable, err := store.OpenTable[store.DB](filepath.Join(*dataDir, "dbs.json"))
	if err != nil {
		return fmt.Errorf("abrindo o estado dos bancos: %w", err)
	}
	dbm := &dbs.Manager{Store: dbTable, Secrets: box, Deployer: dp, Network: network}
	dbm.Reconcile(ctx, func(f string, a ...any) { log.Printf("reconcile: "+f, a...) })
	bkm := &backup.Manager{Dir: filepath.Join(*dataDir, "backups"), Apps: st, DBs: dbm, Deployer: dp}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				bkm.Tick(ctx, logf)
			}
		}
	}()

	rot := &rotate.Rotator{Box: box, Deployer: dp, DBs: dbm, Mode: keyMode, KeyFile: *keyFile, LockFile: lockPath}
	if resumed, err := rot.Resume(); err != nil {
		return fmt.Errorf("concluindo a troca de chave mestra interrompida: %w", err)
	} else if resumed {
		log.Print("troca de chave mestra interrompida foi concluída")
	}
	if keyMode == rotate.ModeLocked && rot.Pending() {
		log.Print(`AVISO: há uma troca de senha interrompida; depois de destravar, rode "minipaas rotate-key" com a senha antiga e a nova`)
	}
	userTable, err := store.OpenTable[users.User](filepath.Join(*dataDir, "users.json"))
	if err != nil {
		return fmt.Errorf("abrindo os usuários: %w", err)
	}

	ownPorts := map[int]string{}
	for label, addr := range map[string]string{"minipaas: API de controle": *apiAddr, "minipaas: proxy HTTP dos apps": *proxyAddr, "minipaas: proxy HTTPS dos apps": *httpsAddr} {
		if _, p, err := net.SplitHostPort(addr); err == nil {
			if n, err := strconv.Atoi(p); err == nil {
				ownPorts[n] = label
			}
		}
	}
	apiSrv := &api.Server{
		Store: st, Deployer: dp, Secrets: box, Token: token, AppURL: appURL, DomainURL: hostURL, AppForHost: px.AppFor, OwnPorts: ownPorts, DBs: dbm, Backups: bkm, Users: &users.Manager{Store: userTable}, Rotator: rot,
		LockFile: apiLockFile,
		OnUnlock: func() {
			log.Print("servidor destravado")
			dp.MigrateLegacy(logf)
		},
	}

	px.HookPath, px.Hook = api.HookPath, http.HandlerFunc(apiSrv.Webhook)

	apiHTTP := &http.Server{Addr: *apiAddr, Handler: apiSrv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	proxyHTTP := &http.Server{Addr: *proxyAddr, Handler: px, ReadHeaderTimeout: 10 * time.Second}

	var httpsHTTP *http.Server
	if *httpsAddr != "" {
		certs := &autocert.Manager{
			Prompt: autocert.AcceptTOS,
			Cache:  autocert.DirCache(filepath.Join(*dataDir, "certs")),
			Email:  *acmeEmail,
			HostPolicy: func(_ context.Context, host string) error {
				if px.Serves(host) {
					return nil
				}
				return fmt.Errorf("minipaas: %q não é o endereço de nenhum app no ar", host)
			},
		}
		if *acmeStaging {
			certs.Client = &acme.Client{DirectoryURL: "https://acme-staging-v02.api.letsencrypt.org/directory"}
		}
		httpsHTTP = &http.Server{Addr: *httpsAddr, Handler: px, TLSConfig: certs.TLSConfig(), ReadHeaderTimeout: 10 * time.Second}
		proxyHTTP.Handler = certs.HTTPHandler(px.RedirectHTTPS(publicPort))
	}

	errc := make(chan error, 3)
	serve := func(s *http.Server, run func() error) {
		go func() {
			if err := run(); !errors.Is(err, http.ErrServerClosed) {
				errc <- fmt.Errorf("%s: %w", s.Addr, err)
			}
		}()
	}
	scheme := "http"
	if useTLS {
		scheme = "https"
		serve(apiHTTP, func() error { return apiHTTP.ListenAndServeTLS(*tlsCert, *tlsKey) })
	} else {
		serve(apiHTTP, apiHTTP.ListenAndServe)
	}
	serve(proxyHTTP, proxyHTTP.ListenAndServe)
	if httpsHTTP != nil {
		serve(httpsHTTP, func() error { return httpsHTTP.ListenAndServeTLS("", "") })
		mode := "Let's Encrypt"
		if *acmeStaging {
			mode = "Let's Encrypt STAGING (certificados de teste, não confiáveis)"
		}
		log.Printf("HTTPS em %s — certificados automáticos via %s; %s só atende o desafio ACME e redireciona", *httpsAddr, mode, *proxyAddr)
	}

	log.Printf("API   em %s://%s", scheme, *apiAddr)
	log.Printf("proxy em http://%s  (apps em %s)", *proxyAddr, hostURL("<nome>."+*domain))

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Print("encerrando (os containers continuam rodando)")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = apiHTTP.Shutdown(shutCtx)
	_ = proxyHTTP.Shutdown(shutCtx)
	if httpsHTTP != nil {
		_ = httpsHTTP.Shutdown(shutCtx)
	}
	return nil
}
