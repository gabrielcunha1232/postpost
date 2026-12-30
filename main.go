package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"minipaas/internal/api"
	"minipaas/internal/envfile"
)

var version = "dev"

const usage = `minipaas — mini PaaS

Uso:
  minipaas server [-api addr] [-proxy addr] [-domain d] [-data dir]
                  [-https addr [-acme-email e] [-acme-staging]] [-trust-proxy]
                  [-key-file arq | -locked] [-tls-cert arq -tls-key arq]
  minipaas deploy [-branch b] [-port n] [-no-env-check] <nome> [repo]
  minipaas apps
  minipaas logs [-f] [-tail n] <nome>
  minipaas rm [-volumes] <nome>              -volumes apaga também os dados

Variáveis de ambiente dos apps (guardadas cifradas no servidor):
  minipaas env list [-reveal] <nome>
  minipaas env set <nome> CHAVE[=valor]...   sem "=valor", pergunta sem mostrar na tela
  minipaas env import <nome> <arquivo .env>
  minipaas env unset <nome> CHAVE...

Domínios próprios (além de <nome>.<domínio base>):
  minipaas domain add <nome> <domínio>       ex.: minipaas domain add loja www.loja.com.br
  minipaas domain list <nome>
  minipaas domain rm <nome> <domínio>

Volumes (diretórios do container que sobrevivem a deploys):
  minipaas volume add <nome> <caminho>       ex.: minipaas volume add meuapp /app/data
  minipaas volume list <nome>
  minipaas volume rm [-delete-data] <nome> <caminho>

Repositório privado (token guardado cifrado; pergunta sem mostrar na tela):
  minipaas git-auth set <nome>
  minipaas git-auth rm <nome>

  minipaas unlock     destrava um servidor iniciado com -locked

"deploy" sem repo refaz o deploy do app com a configuração anterior.

Ambiente:
  MINIPAAS_API    endereço da API (padrão http://127.0.0.1:8081)
  MINIPAAS_TOKEN  token da API (obrigatório quando ela não está em loopback)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "server":
		err = runServer(args)
	case "deploy":
		err = cmdDeploy(args)
	case "apps", "ls":
		err = cmdApps()
	case "logs":
		err = cmdLogs(args)
	case "rm":
		err = cmdRm(args)
	case "env":
		err = cmdEnv(args)
	case "git-auth":
		err = cmdGitAuth(args)
	case "domain", "domains":
		err = cmdDomain(args)
	case "version":
		fmt.Println("minipaas", version)
	case "volume", "volumes":
		err = cmdVolume(args)
	case "unlock":
		err = cmdUnlock()
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "comando desconhecido: %s\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "erro:", err)
		os.Exit(1)
	}
}

func apiBase() string {
	if v := os.Getenv("MINIPAAS_API"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://127.0.0.1:8081"
}

func call(method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, apiBase()+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok := os.Getenv("MINIPAAS_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("não consegui falar com o servidor em %s — rode \"minipaas server\" (%w)", apiBase(), err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, errors.New(strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

func appPath(name, suffix string) string {
	return "/api/apps/" + url.PathEscape(name) + suffix
}

func follow(resp *http.Response, what string) error {
	defer resp.Body.Close()
	rd := bufio.NewReader(resp.Body)
	for {
		line, err := rd.ReadString('\n')
		if msg, ok := strings.CutPrefix(line, api.MarkError); ok {
			return fmt.Errorf("%s falhou: %s", what, strings.TrimSpace(msg))
		}
		if msg, ok := strings.CutPrefix(line, api.MarkOK); ok {
			fmt.Printf("==> %s\n", strings.TrimSpace(msg))
			return nil
		}
		fmt.Print(line)
		if err != nil {
			return fmt.Errorf("a conexão caiu antes do fim (%s); confira com \"minipaas apps\"", what)
		}
	}
}

var stdin = bufio.NewReader(os.Stdin)

func readSecret(prompt string) (string, error) {
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	line, err := stdin.ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("esperava um valor na entrada padrão")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	_, vars, err := envfile.Parse(f, true)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return vars, nil
}

func cmdDeploy(args []string) error {
	fs := flag.NewFlagSet("deploy", flag.ExitOnError)
	branch := fs.String("branch", "", "branch ou tag (padrão: a default do repositório)")
	port := fs.Int("port", 0, "porta em que o app escuta dentro do container (padrão 8080)")
	noEnvCheck := fs.Bool("no-env-check", false, "não barra o deploy se faltarem variáveis listadas no .env.example do repositório")
	fs.Parse(args)
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return errors.New("uso: minipaas deploy [flags] <nome> [repo]")
	}
	name, repo := fs.Arg(0), fs.Arg(1)

	if repo != "" {
		if _, err := os.Stat(repo); err == nil {
			if abs, err := filepath.Abs(repo); err == nil {
				repo = abs
			}
		}
	}
	body := map[string]any{"repo": repo, "branch": *branch, "port": *port, "skip_env_check": *noEnvCheck}
	resp, err := call("POST", appPath(name, "/deploy"), body)
	if err != nil {
		return err
	}
	return follow(resp, "deploy")
}

func cmdEnv(args []string) error {
	const use = "uso: minipaas env <list|set|import|unset> <nome> ..."
	if len(args) < 2 {
		return errors.New(use)
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "list", "ls":
		fs := flag.NewFlagSet("env list", flag.ExitOnError)
		reveal := fs.Bool("reveal", false, "mostra os valores completos")
		fs.Parse(rest)
		if fs.NArg() != 1 {
			return errors.New("uso: minipaas env list [-reveal] <nome>")
		}
		return envList(fs.Arg(0), *reveal)

	case "set":
		name, pairs := rest[0], rest[1:]
		if len(pairs) == 0 {
			return errors.New("uso: minipaas env set <nome> CHAVE[=valor]...")
		}
		set := map[string]string{}
		for _, p := range pairs {
			k, v, hasValue := strings.Cut(p, "=")
			if !hasValue {
				var err error
				if v, err = readSecret(fmt.Sprintf("Valor de %s: ", k)); err != nil {
					return err
				}
			}
			set[k] = v
		}
		return envChange(name, api.EnvChange{Set: set})

	case "import":
		if len(rest) != 2 {
			return errors.New("uso: minipaas env import <nome> <arquivo .env>")
		}
		set, err := readEnvFile(rest[1])
		if err != nil {
			return err
		}

		if port, ok := set["PORT"]; ok {
			delete(set, "PORT")
			fmt.Printf("PORT=%s ignorada: o minipaas define PORT sozinho (8080 por padrão). Se o app só funciona na porta %s, faça o deploy com -port %s\n", port, port, port)
		}
		if len(set) == 0 {
			return fmt.Errorf("%s não tem nenhuma variável para importar", rest[1])
		}
		fmt.Printf("Enviando %d variável(is) de %s\n", len(set), rest[1])
		return envChange(rest[0], api.EnvChange{Set: set})

	case "unset", "rm":
		if len(rest) < 2 {
			return errors.New("uso: minipaas env unset <nome> CHAVE...")
		}
		return envChange(rest[0], api.EnvChange{Unset: rest[1:]})
	}
	return errors.New(use)
}

func envChange(name string, change api.EnvChange) error {
	resp, err := call("POST", appPath(name, "/env"), change)
	if err != nil {
		return err
	}
	return follow(resp, "a alteração das variáveis")
}

func envList(name string, reveal bool) error {
	path := appPath(name, "/env")
	if reveal {
		path += "?reveal=1"
	}
	resp, err := call("GET", path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var vars []api.EnvVar
	if err := json.NewDecoder(resp.Body).Decode(&vars); err != nil {
		return err
	}
	if len(vars) == 0 {
		fmt.Printf("%s não tem variáveis definidas\n", name)
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CHAVE\tVALOR")
	for _, v := range vars {
		fmt.Fprintf(tw, "%s\t%s\n", v.Key, v.Value)
	}
	return tw.Flush()
}

func cmdGitAuth(args []string) error {
	const use = "uso: minipaas git-auth <set|rm> <nome>"
	if len(args) != 2 {
		return errors.New(use)
	}
	sub, name := args[0], args[1]
	switch sub {
	case "set":
		token, err := readSecret("Token de acesso ao repositório: ")
		if err != nil {
			return err
		}
		if token = strings.TrimSpace(token); token == "" {
			return errors.New("token vazio")
		}
		resp, err := call("POST", appPath(name, "/git-auth"), map[string]string{"token": token})
		if err != nil {
			return err
		}
		resp.Body.Close()
		fmt.Printf("token guardado; será usado nos deploys de %s\n", name)
		return nil
	case "rm", "unset":
		resp, err := call("DELETE", appPath(name, "/git-auth"), nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		fmt.Printf("token de %s removido\n", name)
		return nil
	}
	return errors.New(use)
}

func cmdUnlock() error {
	resp, err := call("GET", "/api/status", nil)
	if err != nil {
		return err
	}
	var st api.Status
	err = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if err != nil {
		return err
	}
	switch {
	case !st.LockMode:
		return errors.New("este servidor usa arquivo de chave; não há o que destravar")
	case !st.Locked:
		fmt.Println("o servidor já está destravado")
		return nil
	}

	var pass string
	if st.Initialized {
		if pass, err = readSecret("Senha mestra: "); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(os.Stderr, "Primeiro uso: defina a senha mestra. Ela NÃO pode ser recuperada — se perdê-la, as variáveis guardadas se perdem junto.")
		if pass, err = readSecret("Nova senha mestra: "); err != nil {
			return err
		}
		again, err := readSecret("Repita a senha: ")
		if err != nil {
			return err
		}
		if pass != again {
			return errors.New("as senhas não conferem")
		}
	}
	resp, err = call("POST", "/api/unlock", map[string]string{"passphrase": pass})
	if err != nil {
		return err
	}
	resp.Body.Close()
	fmt.Println("servidor destravado")
	return nil
}

func cmdApps() error {
	resp, err := call("GET", "/api/apps", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var apps []api.AppView
	if err := json.NewDecoder(resp.Body).Decode(&apps); err != nil {
		return err
	}
	if len(apps) == 0 {
		fmt.Println("nenhum app ainda — use: minipaas deploy <nome> <repo>")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NOME\tSTATUS\tSTACK\tCOMMIT\tTOKEN GIT\tURL\tDEPLOY")
	for _, a := range apps {
		when := "-"
		if !a.DeployedAt.IsZero() {
			when = a.DeployedAt.Local().Format("02/01 15:04")
		}
		repo := "-"
		if a.HasToken {
			repo = "sim"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", a.Name, a.Status, dash(a.Kind), dash(a.Commit), repo, a.URL, when)
	}
	tw.Flush()
	for _, a := range apps {
		if a.LastError != "" {
			fmt.Printf("\n%s: último erro: %s\n", a.Name, a.LastError)
		}
	}
	return nil
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func cmdLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	followLogs := fs.Bool("f", false, "acompanha os logs em tempo real")
	tail := fs.Int("tail", 100, "quantas linhas do fim mostrar")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("uso: minipaas logs [-f] [-tail n] <nome>")
	}
	q := url.Values{"tail": {fmt.Sprint(*tail)}}
	if *followLogs {
		q.Set("follow", "1")
	}
	resp, err := call("GET", appPath(fs.Arg(0), "/logs?"+q.Encode()), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

func cmdRm(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ExitOnError)
	withVolumes := fs.Bool("volumes", false, "apaga também os volumes (os dados) do app")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("uso: minipaas rm [-volumes] <nome>")
	}
	name := fs.Arg(0)
	path := appPath(name, "")
	if *withVolumes {
		path += "?volumes=1"
	}
	resp, err := call("DELETE", path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var res api.RemoveResult
	_ = json.NewDecoder(resp.Body).Decode(&res)
	fmt.Printf("%s removido\n", name)
	if len(res.VolumesKept) > 0 {
		fmt.Println("Os dados foram mantidos nestes volumes do Docker:")
		for _, v := range res.VolumesKept {
			fmt.Printf("  %s  (%s)\n", v.Name, v.Path)
		}
		fmt.Printf("Se recriar o app %q com \"volume add\" nos mesmos caminhos, os dados voltam. Para apagar de vez: docker volume rm <nome>\n", name)
	}
	return nil
}

func cmdDomain(args []string) error {
	const use = "uso: minipaas domain <add|list|rm> <nome> [domínio]"
	if len(args) < 2 {
		return errors.New(use)
	}
	switch sub, name, rest := args[0], args[1], args[2:]; sub {
	case "add":
		if len(rest) != 1 {
			return errors.New("uso: minipaas domain add <nome> <domínio>")
		}
		resp, err := call("POST", appPath(name, "/domains"), map[string]string{"domain": rest[0]})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var res api.DomainResult
		if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
			return err
		}
		fmt.Printf("%s agora também responde em %s\n", name, res.URL)
		if len(res.Resolves) == 0 {
			fmt.Printf("ATENÇÃO: %s ainda não resolve no DNS. Crie um registro A (ou CNAME) apontando para o IP do servidor.\n", res.Domain)
		} else {
			fmt.Printf("DNS de %s aponta para %s — confira se é o IP do servidor.\n", res.Domain, strings.Join(res.Resolves, ", "))
		}
		return nil

	case "list", "ls":
		resp, err := call("GET", appPath(name, "/domains"), nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var domains []string
		if err := json.NewDecoder(resp.Body).Decode(&domains); err != nil {
			return err
		}
		if len(domains) == 0 {
			fmt.Printf("%s não tem domínios próprios\n", name)
		}
		for _, d := range domains {
			fmt.Println(d)
		}
		return nil

	case "rm":
		if len(rest) != 1 {
			return errors.New("uso: minipaas domain rm <nome> <domínio>")
		}
		resp, err := call("DELETE", appPath(name, "/domains?"+url.Values{"domain": {rest[0]}}.Encode()), nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		fmt.Printf("%s não responde mais em %s\n", name, rest[0])
		return nil
	}
	return errors.New(use)
}

func cmdVolume(args []string) error {
	const use = "uso: minipaas volume <add|list|rm> <nome> ..."
	if len(args) < 2 {
		return errors.New(use)
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "add":
		if len(rest) != 2 {
			return errors.New("uso: minipaas volume add <nome> <caminho no container>")
		}
		resp, err := call("POST", appPath(rest[0], "/volumes"), map[string]string{"path": rest[1]})
		if err != nil {
			return err
		}
		return follow(resp, "a criação do volume")

	case "list", "ls":
		if len(rest) != 1 {
			return errors.New("uso: minipaas volume list <nome>")
		}
		resp, err := call("GET", appPath(rest[0], "/volumes"), nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var vols []struct{ Name, Path string }
		if err := json.NewDecoder(resp.Body).Decode(&vols); err != nil {
			return err
		}
		if len(vols) == 0 {
			fmt.Printf("%s não tem volumes: tudo que o app grava em disco se perde a cada deploy\n", rest[0])
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "CAMINHO\tVOLUME NO DOCKER")
		for _, v := range vols {
			fmt.Fprintf(tw, "%s\t%s\n", v.Path, v.Name)
		}
		return tw.Flush()

	case "rm":
		fs := flag.NewFlagSet("volume rm", flag.ExitOnError)
		deleteData := fs.Bool("delete-data", false, "apaga os dados em vez de só desligar o volume do app")
		fs.Parse(rest)
		if fs.NArg() != 2 {
			return errors.New("uso: minipaas volume rm [-delete-data] <nome> <caminho>")
		}
		q := url.Values{"path": {fs.Arg(1)}}
		if *deleteData {
			q.Set("delete", "1")
		}
		resp, err := call("DELETE", appPath(fs.Arg(0), "/volumes?"+q.Encode()), nil)
		if err != nil {
			return err
		}
		return follow(resp, "a remoção do volume")
	}
	return errors.New(use)
}
