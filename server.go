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
	"time"

	"minipaas/internal/api"
	"minipaas/internal/deploy"
	"minipaas/internal/docker"
	"minipaas/internal/proxy"
	"minipaas/internal/secrets"
	"minipaas/internal/store"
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := docker.Ping(ctx); err != nil {
		return fmt.Errorf("o Docker não está acessível — ele está rodando? (%w)", err)
	}
	st, err := store.Open(filepath.Join(*dataDir, "apps.json"))
	if err != nil {
		return fmt.Errorf("abrindo o estado: %w", err)
	}

	box := &secrets.Box{}
	lockPath := filepath.Join(*dataDir, "lock.json")
	apiLockFile := ""
	switch {
	case *locked:
		apiLockFile = lockPath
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

	px := proxy.New(*domain)
	dp := &deploy.Deployer{Store: st, Proxy: px, Secrets: box, DataDir: *dataDir}
	dp.MigrateLegacy(logf)

	dp.Reconcile(ctx, func(f string, a ...any) { log.Printf("reconcile: "+f, a...) })

	_, proxyPort, err := net.SplitHostPort(*proxyAddr)
	if err != nil {
		return fmt.Errorf("endereço do proxy inválido: %w", err)
	}
	appURL := func(name string) string {
		if proxyPort == "80" {
			return fmt.Sprintf("http://%s.%s", name, *domain)
		}
		return fmt.Sprintf("http://%s.%s:%s", name, *domain, proxyPort)
	}
	apiSrv := &api.Server{
		Store: st, Deployer: dp, Secrets: box, Token: token, AppURL: appURL,
		LockFile: apiLockFile,
		OnUnlock: func() {
			log.Print("servidor destravado")
			dp.MigrateLegacy(logf)
		},
	}

	apiHTTP := &http.Server{Addr: *apiAddr, Handler: apiSrv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	proxyHTTP := &http.Server{Addr: *proxyAddr, Handler: px, ReadHeaderTimeout: 10 * time.Second}

	errc := make(chan error, 2)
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

	log.Printf("API   em %s://%s", scheme, *apiAddr)
	log.Printf("proxy em http://%s  (apps em http://<nome>.%s:%s)", *proxyAddr, *domain, proxyPort)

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
	return nil
}
