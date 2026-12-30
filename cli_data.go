package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"minipaas/internal/api"
)

type dbInfo struct {
	Name        string `json:"name"`
	Engine      string `json:"engine"`
	Volume      string `json:"volume"`
	HostPort    int    `json:"host_port"`
	Public      bool   `json:"public"`
	Running     bool   `json:"running"`
	InternalURL string `json:"internal_url"`
	ExternalURL string `json:"external_url"`
	Links       []struct {
		App string `json:"app"`
		Var string `json:"var"`
	} `json:"links"`
}

func cmdDB(args []string) error {
	const use = "uso: minipaas db <create|list|info|link|unlink|rm> ..."
	if len(args) < 1 {
		return errors.New(use)
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "create":
		fs := flag.NewFlagSet("db create", flag.ExitOnError)
		public := fs.Bool("public", false, "publica a porta do banco em todas as interfaces (acessível pela internet se o firewall permitir)")
		port := fs.Int("port", 0, "porta fixa no servidor (padrão: uma livre, escolhida na criação)")
		fs.Parse(rest)
		if fs.NArg() != 2 {
			return errors.New("uso: minipaas db create [-public] [-port n] <postgres|mysql|redis> <nome>")
		}
		resp, err := call("POST", "/api/dbs", map[string]any{"engine": fs.Arg(0), "name": fs.Arg(1), "public": *public, "port": *port})
		if err != nil {
			return err
		}
		return follow(resp, "a criação do banco")

	case "list", "ls":
		resp, err := call("GET", "/api/dbs", nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var list []dbInfo
		if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("nenhum banco ainda — use: minipaas db create postgres <nome>")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NOME\tTIPO\tSTATUS\tPORTA\tALCANCE\tAPPS LIGADOS")
		for _, d := range list {
			status, scope := "parado", "local"
			if d.Running {
				status = "no ar"
			}
			if d.Public {
				scope = "exposta"
			}
			var apps []string
			for _, l := range d.Links {
				apps = append(apps, l.App)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", d.Name, d.Engine, status, d.HostPort, scope, dash(strings.Join(apps, ", ")))
		}
		return tw.Flush()

	case "info":
		fs := flag.NewFlagSet("db info", flag.ExitOnError)
		reveal := fs.Bool("reveal", false, "mostra a senha nos endereços")
		fs.Parse(rest)
		if fs.NArg() != 1 {
			return errors.New("uso: minipaas db info [-reveal] <nome>")
		}
		path := "/api/dbs/" + url.PathEscape(fs.Arg(0))
		if *reveal {
			path += "?reveal=1"
		}
		resp, err := call("GET", path, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var d dbInfo
		if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
			return err
		}
		fmt.Printf("banco:      %s (%s)\nvolume:     %s\n", d.Name, d.Engine, d.Volume)
		fmt.Printf("dos apps:   %s\nde fora:    %s\n", d.InternalURL, d.ExternalURL)
		if !d.Public {
			fmt.Printf("            (porta só local; da sua máquina use um túnel: ssh -L %d:127.0.0.1:%d usuario@servidor)\n", d.HostPort, d.HostPort)
		}
		for _, l := range d.Links {
			fmt.Printf("ligado a:   %s (variável %s)\n", l.App, l.Var)
		}
		return nil

	case "link":
		fs := flag.NewFlagSet("db link", flag.ExitOnError)
		as := fs.String("as", "", "nome da variável (padrão: DATABASE_URL, ou REDIS_URL para redis)")
		fs.Parse(rest)
		if fs.NArg() != 2 {
			return errors.New("uso: minipaas db link [-as VAR] <app> <banco>")
		}
		resp, err := call("POST", "/api/dbs/"+url.PathEscape(fs.Arg(1))+"/links", map[string]string{"app": fs.Arg(0), "var": *as})
		if err != nil {
			return err
		}
		return follow(resp, "a ligação ao banco")

	case "unlink":
		if len(rest) != 2 {
			return errors.New("uso: minipaas db unlink <app> <banco>")
		}
		resp, err := call("DELETE", "/api/dbs/"+url.PathEscape(rest[1])+"/links?"+url.Values{"app": {rest[0]}}.Encode(), nil)
		if err != nil {
			return err
		}
		return follow(resp, "o desligamento do banco")

	case "rm":
		fs := flag.NewFlagSet("db rm", flag.ExitOnError)
		deleteData := fs.Bool("delete-data", false, "apaga também os dados")
		force := fs.Bool("force", false, "remove mesmo com apps ligados")
		fs.Parse(rest)
		if fs.NArg() != 1 {
			return errors.New("uso: minipaas db rm [-delete-data] [-force] <nome>")
		}
		q := url.Values{}
		if *deleteData {
			q.Set("data", "1")
		}
		if *force {
			q.Set("force", "1")
		}
		resp, err := call("DELETE", "/api/dbs/"+url.PathEscape(fs.Arg(0))+"?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var res struct {
			VolumeKept string `json:"volume_kept"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&res)
		fmt.Printf("banco %s removido\n", fs.Arg(0))
		if res.VolumeKept != "" {
			fmt.Printf("Os dados foram mantidos no volume %s do Docker. Para apagar de vez: docker volume rm %s\n", res.VolumeKept, res.VolumeKept)
		}
		return nil
	}
	return errors.New(use)
}

func cmdBackup(args []string) error {
	const use = "uso: minipaas backup <run|list|restore|schedule> <alvo> ...   (alvo = app, ou db:<banco>)"
	if len(args) < 2 {
		return errors.New(use)
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "run":
		fs := flag.NewFlagSet("backup run", flag.ExitOnError)
		live := fs.Bool("live", false, "não para o app durante a cópia (sem queda, mas o arquivo pode sair inconsistente)")
		fs.Parse(rest)
		if fs.NArg() != 1 {
			return errors.New("uso: minipaas backup run [-live] <alvo>")
		}
		resp, err := call("POST", "/api/backups", map[string]any{"target": fs.Arg(0), "live": *live})
		if err != nil {
			return err
		}
		return follow(resp, "o backup")

	case "list", "ls":
		target := url.Values{"target": {rest[0]}}.Encode()
		resp, err := call("GET", "/api/backups?"+target, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var files []struct {
			Name string    `json:"name"`
			Size int64     `json:"size"`
			At   time.Time `json:"at"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&files); err != nil {
			return err
		}
		if len(files) == 0 {
			fmt.Printf("%s não tem backups\n", rest[0])
		} else {
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ARQUIVO\tTAMANHO\tDATA")
			for _, f := range files {
				fmt.Fprintf(tw, "%s\t%.1f KB\t%s\n", f.Name, float64(f.Size)/1024, f.At.Local().Format("02/01 15:04"))
			}
			tw.Flush()
		}
		r2, err := call("GET", "/api/backups/schedule?"+target, nil)
		if err != nil {
			return nil
		}
		defer r2.Body.Close()
		var sched *struct {
			Every string `json:"every"`
			Keep  int    `json:"keep"`
		}
		if json.NewDecoder(r2.Body).Decode(&sched) == nil && sched != nil {
			fmt.Printf("\nagendado: a cada %s, guardando os %d mais recentes\n", sched.Every, sched.Keep)
		} else {
			fmt.Println("\nsem agendamento (veja minipaas backup schedule)")
		}
		return nil

	case "restore":
		if len(rest) != 2 {
			return errors.New("uso: minipaas backup restore <alvo> <arquivo>")
		}
		resp, err := call("POST", "/api/backups/restore", map[string]string{"target": rest[0], "file": rest[1]})
		if err != nil {
			return err
		}
		return follow(resp, "a restauração")

	case "schedule":
		fs := flag.NewFlagSet("backup schedule", flag.ExitOnError)
		every := fs.String("every", "24h", "intervalo entre backups (mínimo 1h)")
		keep := fs.Int("keep", 7, "quantos backups manter")
		live := fs.Bool("live", false, "não para o app durante a cópia")
		off := fs.Bool("off", false, "desliga o agendamento")
		fs.Parse(rest)
		if fs.NArg() != 1 {
			return errors.New("uso: minipaas backup schedule [-every 24h] [-keep 7] [-live] [-off] <alvo>")
		}
		resp, err := call("POST", "/api/backups/schedule", api.ScheduleRequest{Target: fs.Arg(0), Every: *every, Keep: *keep, Live: *live, Off: *off})
		if err != nil {
			return err
		}
		resp.Body.Close()
		if *off {
			fmt.Printf("agendamento de %s desligado\n", fs.Arg(0))
		} else {
			fmt.Printf("%s: backup a cada %s, guardando os %d mais recentes\n", fs.Arg(0), *every, *keep)
		}
		return nil
	}
	return errors.New(use)
}
