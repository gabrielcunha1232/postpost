package builder

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Plan struct {
	Kind       string
	Dockerfile string
}

var ErrUnknownStack = errors.New("não achei Dockerfile, go.mod, package.json, requirements.txt nem index.html na raiz do repositório")

func Detect(dir string, port int) (Plan, error) {
	has := func(name string) bool {
		st, err := os.Stat(filepath.Join(dir, name))
		return err == nil && !st.IsDir()
	}
	if has("Dockerfile") {
		return Plan{Kind: "dockerfile"}, nil
	}

	web := procfileWeb(filepath.Join(dir, "Procfile"))
	cmd := func(def string) string {
		if web != "" {
			return fmt.Sprintf("CMD [\"sh\", \"-c\", %q]", web)
		}
		return def
	}

	switch {
	case has("go.mod"):
		return Plan{Kind: "go", Dockerfile: fmt.Sprintf(`# gerado pelo minipaas (go)
FROM golang:alpine AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/app .

FROM alpine:3
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=build /out/app /app/app
ENV PORT=%d
EXPOSE %d
%s
`, port, port, cmd(`CMD ["/app/app"]`))}, nil

	case has("package.json"):
		return Plan{Kind: "node", Dockerfile: fmt.Sprintf(`# gerado pelo minipaas (node)
FROM node:22-alpine
WORKDIR /app
COPY package*.json ./
RUN npm install --omit=dev
COPY . .
ENV NODE_ENV=production PORT=%d
EXPOSE %d
%s
`, port, port, cmd(`CMD ["npm", "start"]`))}, nil

	case has("requirements.txt"):
		entry := "app.py"
		if !has("app.py") && has("main.py") {
			entry = "main.py"
		}
		return Plan{Kind: "python", Dockerfile: fmt.Sprintf(`# gerado pelo minipaas (python)
FROM python:3.13-slim
WORKDIR /app
COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt
COPY . .
ENV PYTHONUNBUFFERED=1 PORT=%d
EXPOSE %d
%s
`, port, port, cmd(fmt.Sprintf(`CMD ["python", %q]`, entry)))}, nil

	case has("index.html"):
		return Plan{Kind: "static", Dockerfile: fmt.Sprintf(`# gerado pelo minipaas (site estático)
FROM busybox:stable
WORKDIR /www
COPY . .
ENV PORT=%d
EXPOSE %d
CMD ["sh", "-c", "httpd -f -p ${PORT} -h /www"]
`, port, port)}, nil
	}
	return Plan{}, ErrUnknownStack
}

func procfileWeb(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "web:"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}
