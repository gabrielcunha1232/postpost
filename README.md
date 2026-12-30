# minipaas

Um PaaS de bolso em Go: você aponta um repositório Git e ele gera a imagem,
sobe o container e configura o proxy. Quase só biblioteca padrão (as únicas
dependências são `golang.org/x/term`, para ler senhas sem eco, e
`golang.org/x/crypto`, para os certificados Let's Encrypt); `git` e
`docker` são chamados pela linha de comando.

## Requisitos

- Go 1.26+
- Git
- Docker rodando (Docker Desktop no Windows)

## Uso

```sh
go build -o minipaas.exe .

# terminal 1: o servidor (API em :8081, proxy em :8080)
./minipaas.exe server

# terminal 2
./minipaas.exe deploy meuapp https://github.com/usuario/repo.git
./minipaas.exe deploy -branch dev -port 3000 meuapp <repo>
./minipaas.exe deploy meuapp          # refaz o deploy com a mesma configuração
./minipaas.exe apps
./minipaas.exe logs -f meuapp
./minipaas.exe rm meuapp
```

O app fica em `http://meuapp.localhost:8080` (navegadores resolvem
`*.localhost` sozinhos; no curl use `-H "Host: meuapp.localhost"`).

O repositório pode ser uma URL ou um caminho local com `.git`.

## Variáveis de ambiente (segredos)

O `.env` fica só na sua máquina. Você envia as variáveis para o servidor,
que as guarda **cifradas** e as entrega ao container na hora de subir.
Nenhum `.env` é escrito no servidor, no repositório clonado ou na imagem.

```sh
./minipaas.exe env import meuapp .env        # envia um .env inteiro
./minipaas.exe env set meuapp JWT_SECRET     # pergunta o valor sem mostrar na tela
./minipaas.exe env set meuapp DEBUG=1        # valor na linha de comando (fica no histórico)
./minipaas.exe env list meuapp               # nomes e valores mascarados
./minipaas.exe env list -reveal meuapp       # valores completos
./minipaas.exe env unset meuapp DEBUG
```

- Dá para definir as variáveis **antes** do primeiro deploy.
- Com o app no ar, mudar uma variável sobe um container novo com a mesma
  imagem (sem rebuild). Se ele não ficar saudável, a mudança é descartada
  e o app segue como estava.
- `PORT` é reservada: quem define é o minipaas (`-port` no deploy).

### Conferência com o `.env.example`

Se o repositório tiver um `.env.example` (ou `.env.sample`,
`.env.template`, `.env.dist`) na raiz, o deploy confere, logo após
clonar, se todas as variáveis listadas ali estão definidas no app. Se
faltar alguma, ele para antes do build e diz quais são. Só os nomes
contam: os valores de exemplo nunca são usados.

```sh
./minipaas.exe deploy -no-env-check meuapp     # só avisa, para variáveis opcionais
```

O deploy também avisa se encontrar um `.env` commitado no repositório.

### Onde fica a chave mestra

As variáveis são cifradas com AES-256-GCM. Há dois modos:

| Modo | Como iniciar | Onde está a chave | Depois de um reboot |
|---|---|---|---|
| Arquivo (padrão) | `minipaas server` | `-key-file`, fora do diretório de dados (`%AppData%\minipaas\master.key` ou `~/.config/minipaas/master.key`) | volta sozinho |
| Travado | `minipaas server -locked` | só em memória, derivada de uma senha | apps seguem no ar; deploys e variáveis esperam `minipaas unlock` |

No modo arquivo, **faça uma cópia da chave**: sem ela as variáveis
guardadas não abrem. Também é possível passá-la por `MINIPAAS_MASTER_KEY`
(32 bytes em base64). No modo travado a senha não pode ser recuperada.

O que isso protege: backup ou cópia do diretório de dados, a API e o
histórico do terminal. O que não protege: quem tem acesso ao Docker do
servidor vê as variáveis com `docker inspect`, e quem é root com o
servidor destravado alcança a chave em memória.

## Volumes (dados persistentes)

O container é descartável: a cada deploy ou mudança de variável nasce
um novo, e tudo que o app gravou em disco some. Para guardar um
diretório (banco SQLite, uploads), declare um volume:

```sh
./minipaas.exe volume add meuapp /app/data     # caminho DENTRO do container
./minipaas.exe volume list meuapp
./minipaas.exe volume rm meuapp /app/data               # desliga; os dados ficam no Docker
./minipaas.exe volume rm -delete-data meuapp /app/data  # desliga e apaga os dados
./minipaas.exe rm meuapp             # apaga o app, mantém os volumes
./minipaas.exe rm -volumes meuapp    # apaga o app e os dados
```

- **App já no ar com dados**: o `volume add` para o container, copia o
  conteúdo atual do diretório para o volume (com donos e permissões) e
  só então sobe o novo. Um volume que já tem conteúdo nunca é sobrescrito.
- **Deploy com volume tem alguns segundos de queda**: o container antigo
  é parado antes de o novo subir, para não haver dois processos gravando
  nos mesmos dados. Se o novo não ficar saudável, o antigo é religado.
  Apps sem volume continuam com deploy sem queda.
- **Aviso automático**: se a imagem declara `VOLUME` num caminho que o
  app não persiste, o deploy avisa e mostra o comando.
- **Monte um diretório só de dados**, nunca o diretório do código
  (`/app`): o volume esconderia a versão nova a cada deploy.
- O nome do volume é fixo por app e caminho (`minipaas-<app>-<caminho>-<hash>`),
  então recriar o app com o mesmo `volume add` reencontra os dados.

Backup de um volume, com o app parado ou num momento sem escrita:

```sh
docker run --rm -v <volume>:/dados -v ${PWD}:/backup busybox tar -czf /backup/dados.tgz -C /dados .
```

## Repositório privado

Não é preciso ter o projeto na máquina: o servidor clona direto do
GitHub. Para um repositório privado, cadastre um token de acesso do app:

```sh
./minipaas.exe git-auth set meuapp     # pergunta o token sem mostrar na tela
./minipaas.exe deploy meuapp https://github.com/usuario/privado.git
./minipaas.exe git-auth rm meuapp
```

No GitHub, crie um *fine-grained personal access token* restrito a esse
repositório, com permissão **Contents: Read-only**. Para outros
provedores, informe no formato `usuario:token`.

O token fica cifrado como as variáveis, nunca é devolvido pela API, e
chega ao `git` por variável de ambiente: não aparece na linha de
comando, na URL nem no `.git/config` do clone. Só funciona com URLs
`https://` (clone por SSH com deploy key ainda não é suportado). Sem
token, o `git` usa as credenciais que a própria máquina tiver.

### Alternativa: deploy key SSH

Em vez de um token (que costuma dar acesso a vários repositórios), o
minipaas pode gerar um par de chaves SSH exclusivo do app:

```
minipaas git-auth deploy-key loja     # mostra a chave pública
```

Cadastre a chave pública no GitHub (repositório > Settings > Deploy
keys, sem acesso de escrita) e use a URL SSH no deploy:
`minipaas deploy loja git@github.com:usuario/repo.git`. A chave privada
fica cifrada no servidor e dá acesso de leitura a esse único
repositório.

## Em uma VPS

O mesmo binário é servidor e cliente. Na VPS roda o `minipaas server`;
os comandos podem ser dados de dentro dela (por SSH) ou da sua máquina.

### 1. Gerar o binário Linux

```powershell
.\build.ps1        # gera minipaas.exe e dist/minipaas-linux-{amd64,arm64}
```

Ou à mão: `$env:GOOS="linux"; $env:GOARCH="amd64"; $env:CGO_ENABLED="0"; go build -o dist/minipaas-linux-amd64 .`

### 2. Instalar na VPS

A VPS precisa de Docker e Git (`apt install docker.io git`).

```sh
scp dist/minipaas-linux-amd64 root@SUA_VPS:/usr/local/bin/minipaas
scp deploy/minipaas.service  root@SUA_VPS:/etc/systemd/system/
scp deploy/env.example       root@SUA_VPS:/etc/minipaas/env     # crie /etc/minipaas antes

# na VPS
chmod +x /usr/local/bin/minipaas
chmod 600 /etc/minipaas/env && nano /etc/minipaas/env   # domínio base e e-mail
systemctl daemon-reload && systemctl enable --now minipaas
journalctl -u minipaas -f
```

O serviço guarda o estado em `/var/lib/minipaas` e a chave mestra em
`/etc/minipaas/master.key` (faça uma cópia dela).

### 3. DNS

Aponte um registro A curinga `*.apps.exemplo.com` para o IP da VPS. Cada
app responde em `https://<nome>.apps.exemplo.com`.

### 4. HTTPS: dois cenários

**minipaas na borda (o que a unit do systemd faz).** Ele escuta em 80 e
443 e emite certificados Let's Encrypt sozinho, no primeiro acesso a
cada endereço:

```sh
minipaas server -proxy :80 -https :443 -domain apps.exemplo.com -acme-email voce@exemplo.com
```

- A porta 80 só responde ao desafio do Let's Encrypt e redireciona para HTTPS.
- Só são emitidos certificados para endereços de apps que estão no ar.
- Use `-acme-staging` nos primeiros testes: o Let's Encrypt de produção
  limita emissões por domínio, o de testes não (mas o certificado não é
  confiável no navegador).
- As portas 80 e 443 precisam estar liberadas no firewall da VPS.

**Atrás de nginx, Caddy ou túnel (Cloudflare Tunnel etc.).** Quem já
tem um proxy na frente deixa o minipaas em HTTP local e termina o HTTPS
no outro proxy:

```sh
minipaas server -proxy 127.0.0.1:8080 -domain apps.exemplo.com -trust-proxy
```

```nginx
server {
    listen 443 ssl;
    server_name *.apps.exemplo.com loja.com.br;
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}
```

O essencial é repassar o `Host` original: é por ele que o minipaas
escolhe o app. `-trust-proxy` faz os apps receberem o IP e o protocolo
reais do visitante; não use essa opção com o minipaas exposto direto.

### 5. Domínios próprios

```sh
minipaas domain add loja www.loja.com.br
minipaas domain list loja
minipaas domain rm loja www.loja.com.br
```

Crie no DNS do domínio um registro A (ou CNAME) para a VPS. O comando
avisa se o domínio ainda não resolve. No modo borda, o certificado sai
sozinho no primeiro acesso.

### 6. Dar comandos da sua máquina

**Túnel SSH (recomendado):** a API continua em `127.0.0.1` na VPS.

```sh
ssh -N -L 8081:127.0.0.1:8081 usuario@sua-vps     # deixe aberto
./minipaas.exe apps                               # fala com a VPS pelo túnel
```

**API exposta com TLS e token:** inicie com `-api 0.0.0.0:8443 -tls-cert
cert.pem -tls-key key.pem` e defina `MINIPAAS_TOKEN` em `/etc/minipaas/env`.
Na sua máquina: `MINIPAAS_API=https://paas.exemplo.com:8443` e o mesmo
`MINIPAAS_TOKEN`. Fora do loopback o servidor se recusa a iniciar sem
token (mínimo 24 caracteres) e avisa se estiver sem TLS.

## Histórico e rollback

Cada deploy que dá certo vira uma versão (`v1`, `v2`...). As 5 mais
recentes ficam guardadas, com a imagem pronta — voltar não refaz o build.

```
minipaas releases loja
minipaas rollback loja        # volta para a versão anterior
minipaas rollback loja 3      # volta para a v3
```

O rollback troca só o código: variáveis de ambiente, volumes e bancos
continuam como estão. Se a versão antiga não subir, a atual segue no ar.

`minipaas logs -deploy loja` mostra a saída do último deploy (útil
quando ele foi disparado por webhook e ninguém estava olhando).

## Limites e réplicas

```
minipaas limits -memory 512m -cpus 0.5 loja   # 0 tira o limite
minipaas limits loja                          # mostra os atuais
minipaas scale loja 3                         # 3 containers; o proxy alterna entre eles
minipaas logs -replica 2 loja
```

Sem limite, um app com vazamento de memória derruba a VPS inteira; com
limite, só ele é reiniciado. Réplicas servem para aguentar mais carga e
para o app continuar respondendo se um container cair. Apps com volume
ficam em 1 réplica (várias gravando no mesmo arquivo corrompem dados) —
o estado compartilhado deve ir para um banco.

## Deploy automático a cada push (webhook)

```
minipaas webhook enable loja
```

O comando mostra uma URL e um segredo para cadastrar no GitHub
(Settings > Webhooks, tipo `application/json`, só o evento push). A
partir daí, cada push na branch do app dispara um deploy. O minipaas só
aceita chamadas assinadas com o segredo; pushes em outras branches são
ignorados. O GitHub precisa alcançar a URL — ou seja, funciona na VPS,
não em `localhost`.

## Bancos de dados

```
minipaas db create postgres dados     # também: mysql, redis
minipaas db link loja dados           # injeta DATABASE_URL no app e reinicia
minipaas db list
minipaas db info -reveal dados        # endereços com a senha
minipaas db unlink loja dados
minipaas db rm dados                  # mantém os dados; -delete-data apaga
```

Cada banco é um container com volume próprio e senha gerada (cifrada
com a chave mestra). Os apps falam com ele por uma rede interna do
Docker, pelo nome `minipaas-db-<nome>` — esse tráfego não passa pela
internet. `link` grava a URL completa em `DATABASE_URL` (`REDIS_URL`
para redis; `-as OUTRA_VAR` troca o nome).

A porta do banco no servidor fica só em `127.0.0.1`. Para acessar da sua
máquina (DBeaver, psql), use um túnel SSH — `db info` mostra o comando.
`db create -public` abre a porta para fora; evite: banco exposto na
internet é alvo constante de ataques de senha.

## Backups

O alvo é o nome de um app (copia os volumes dele) ou `db:<banco>`.

```
minipaas backup run db:dados
minipaas backup run loja               # para o app durante a cópia; -live não para
minipaas backup list db:dados
minipaas backup restore db:dados 20261230-170156.sql.gz
minipaas backup schedule -every 24h -keep 7 db:dados
minipaas backup schedule -off db:dados
```

Os arquivos ficam em `<dados>/backups/`. Restaurar **substitui** o
conteúdo atual pelo do arquivo. Dois cuidados:

- os backups não são cifrados e ficam no mesmo disco: copie-os para fora
  da VPS (rsync, bucket), senão perder o servidor é perder tudo;
- um backup só vale depois de testado: restaure um de vez em quando.

## Portas abertas

```
minipaas ports
```

Lista o que está em escuta no servidor, quem é o dono (o próprio
minipaas, um container, outro processo) e o alcance: `local` só aceita
conexões da própria máquina; `exposta` aceita de fora — se chegam ou
não depende do firewall. O esperado em uma VPS é ver expostas apenas
22 (SSH), 80 e 443.

## Usuários e permissões

Sem usuários, o acesso é pelo `MINIPAAS_TOKEN` do servidor (admin
total). Para dar acesso a outras pessoas sem entregar esse token:

```
minipaas user add -role deployer maria   # mostra o token dela, uma única vez
minipaas user list
minipaas user rm maria
minipaas whoami
```

| Papel      | Pode                                                               |
|------------|--------------------------------------------------------------------|
| `viewer`   | consultar apps, logs, versões, portas (segredos sempre mascarados) |
| `deployer` | o anterior + deploy, rollback, variáveis, limites, réplicas, backup |
| `admin`    | tudo: remover, revelar segredos, bancos, domínios, usuários, chave  |

Cada pessoa usa o próprio token em `MINIPAAS_TOKEN`. O servidor guarda
só o hash. Os papéis evitam acidentes e limitam o estrago de um token
vazado, mas não isolam um `deployer` mal-intencionado: quem pode
implantar código pode fazer esse código ler as variáveis do app.

## Trocar a chave mestra

```
minipaas rotate-key
```

Gera uma chave nova, recifra tudo (variáveis, tokens, senhas de banco,
deploy keys) e substitui o arquivo de chave. Faça isso se a chave pode
ter vazado ou quando alguém com acesso a ela sai do time — e refaça a
cópia de segurança, porque a antiga deixa de servir. No modo travado, o
comando troca a senha. Se o servidor cair no meio, a troca é concluída
sozinha na próxima inicialização.

## O contrato com o app

- Ele precisa escutar HTTP na porta da variável `PORT` (padrão 8080,
  mude com `-port`).
- Se houver `Dockerfile` na raiz, ele é usado. Senão a stack é detectada
  e o Dockerfile é gerado:

| Arquivo na raiz    | Stack   | Comando padrão                   |
|--------------------|---------|----------------------------------|
| `go.mod`           | go      | binário compilado                |
| `package.json`     | node    | `npm start`                      |
| `requirements.txt` | python  | `python app.py` (ou `main.py`)   |
| `index.html`       | static  | `busybox httpd`                  |

Um `Procfile` com a linha `web: <comando>` substitui o comando padrão.

## Como funciona um deploy

1. `git clone --depth 1` em `~/.minipaas/repos/<app>`
2. detecta a stack e, se preciso, gera o Dockerfile
3. `docker build -t minipaas/<app>:<commit>`
4. `docker run -d -p 127.0.0.1::<porta>` — porta aleatória, ao lado da versão antiga
5. espera o app responder HTTP (até 60s)
6. troca a rota no proxy e só então remove o container antigo

(Com volumes a ordem muda: o antigo é parado antes do passo 4 — veja
"Volumes".)

Se qualquer passo falhar, a versão anterior continua no ar.

## Mapa do código

| Caminho                   | Papel                                              |
|---------------------------|----------------------------------------------------|
| `main.go`, `cli_*.go`     | CLI (cliente da API)                               |
| `server.go`               | sobe API + proxy, reconcilia o estado ao iniciar   |
| `deploy/`                 | unit do systemd e exemplo de configuração da VPS   |
| `build.ps1`               | gera os binários Windows e Linux                   |
| `internal/deploy`         | pipeline de deploy, versões, réplicas, webhooks    |
| `internal/builder`        | detecção de stack e geração de Dockerfile          |
| `internal/docker`         | casca sobre a CLI do Docker                        |
| `internal/proxy`          | proxy reverso com roteamento por `Host`            |
| `internal/api`            | API HTTP de controle e checagem de permissões      |
| `internal/dbs`            | bancos de dados gerenciados                        |
| `internal/backup`         | backups, restauração e agendamento                 |
| `internal/ports`          | leitura das portas em escuta no sistema            |
| `internal/users`          | usuários, papéis e tokens                          |
| `internal/rotate`         | troca da chave mestra                              |
| `internal/envfile`        | leitura de arquivos `.env`                         |
| `internal/secrets`        | cifra dos segredos e chave mestra                  |
| `internal/store`          | estado em arquivos JSON (`apps`, `dbs`, `users`)   |

## Segurança

- A API fica em `127.0.0.1` por padrão, recusa requisições vindas de
  páginas web e nunca devolve segredos na listagem de apps.
- Segredos (variáveis, tokens, senhas de banco, deploy keys) ficam
  cifrados em disco; tokens de usuário, só como hash.
- Bancos e containers publicam portas apenas em `127.0.0.1`, salvo
  pedido explícito (`db create -public`).
- Backups não são cifrados: proteja a pasta e as cópias externas.
- Fazer deploy de um repositório é executar o código dele: só implante
  o que você confia.

## Ideias para evoluir

- envio automático dos backups para fora do servidor (S3, rsync)
- backups cifrados
- painel web
- métricas de uso (CPU, memória, requisições) por app
- deploy sem queda para apps com volume
