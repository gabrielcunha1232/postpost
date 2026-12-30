package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"text/tabwriter"
	"time"

	"minipaas/internal/api"
)

func cmdUser(args []string) error {
	const use = "uso: minipaas user <add|list|rm> ..."
	if len(args) < 1 {
		return errors.New(use)
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "add":
		fs := flag.NewFlagSet("user add", flag.ExitOnError)
		role := fs.String("role", "deployer", "viewer (só consulta), deployer (deploy, variáveis, backup) ou admin (tudo)")
		fs.Parse(rest)
		if fs.NArg() != 1 {
			return errors.New("uso: minipaas user add [-role viewer|deployer|admin] <nome>")
		}
		resp, err := call("POST", "/api/users", map[string]string{"name": fs.Arg(0), "role": *role})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var res struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
			return err
		}
		fmt.Printf("usuário %s (%s) criado. Token — aparece só agora:\n\n  %s\n\n", fs.Arg(0), *role, res.Token)
		fmt.Println("Quem for usar define MINIPAAS_TOKEN com esse valor. Para trocar o token, rode o comando de novo.")
		return nil

	case "list", "ls":
		resp, err := call("GET", "/api/users", nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var list []struct {
			Name      string    `json:"name"`
			Role      string    `json:"role"`
			CreatedAt time.Time `json:"created_at"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("nenhum usuário — o acesso é pelo MINIPAAS_TOKEN do servidor (ou livre, se a API está só em 127.0.0.1 sem token)")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NOME\tPAPEL\tCRIADO")
		for _, u := range list {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", u.Name, u.Role, u.CreatedAt.Local().Format("02/01/2006"))
		}
		return tw.Flush()

	case "rm":
		if len(rest) != 1 {
			return errors.New("uso: minipaas user rm <nome>")
		}
		resp, err := call("DELETE", "/api/users/"+url.PathEscape(rest[0]), nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		fmt.Printf("usuário %s removido; o token dele deixou de valer\n", rest[0])
		return nil
	}
	return errors.New(use)
}

func cmdWhoami() error {
	resp, err := call("GET", "/api/whoami", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var id api.Identity
	if err := json.NewDecoder(resp.Body).Decode(&id); err != nil {
		return err
	}
	fmt.Printf("%s (%s)\n", id.Name, id.Role)
	return nil
}

func cmdRotateKey() error {
	resp, err := call("GET", "/api/rotate-key", nil)
	if err != nil {
		return err
	}
	var info api.RotateInfo
	err = json.NewDecoder(resp.Body).Decode(&info)
	resp.Body.Close()
	if err != nil {
		return err
	}
	body := map[string]string{}
	if info.Mode == "locked" {
		if info.Pending {
			fmt.Println("Há uma troca de senha interrompida: informe a senha antiga e a mesma senha nova daquela vez.")
		}
		oldPass, err := readSecret("Senha atual: ")
		if err != nil {
			return err
		}
		newPass, err := readSecret("Senha nova: ")
		if err != nil {
			return err
		}
		again, err := readSecret("Repita a senha nova: ")
		if err != nil {
			return err
		}
		if newPass != again {
			return errors.New("as senhas novas não conferem")
		}
		body["old"], body["new"] = oldPass, newPass
	}
	resp, err = call("POST", "/api/rotate-key", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var res struct {
		Resealed int `json:"resealed"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&res)
	if info.Mode == "locked" {
		fmt.Printf("senha trocada; %d item(ns) recifrado(s). A senha antiga não abre mais nada.\n", res.Resealed)
	} else {
		fmt.Printf("chave mestra trocada; %d item(ns) recifrado(s). Refaça a cópia de segurança do arquivo de chave: a cópia antiga não serve mais.\n", res.Resealed)
	}
	return nil
}
