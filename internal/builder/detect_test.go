package builder

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		kind  string
		want  string
	}{
		{"dockerfile vence", map[string]string{"Dockerfile": "FROM scratch", "go.mod": "module x"}, "dockerfile", ""},
		{"go", map[string]string{"go.mod": "module x"}, "go", "go build"},
		{"node", map[string]string{"package.json": "{}"}, "node", `CMD ["npm", "start"]`},
		{"python main.py", map[string]string{"requirements.txt": "", "main.py": ""}, "python", `CMD ["python", "main.py"]`},
		{"static", map[string]string{"index.html": "<h1>oi</h1>"}, "static", "httpd -f"},
		{"procfile", map[string]string{"package.json": "{}", "Procfile": "worker: x\nweb: node server.js\n"}, "node", `CMD ["sh", "-c", "node server.js"]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, c.files)
			p, err := Detect(dir, 3000)
			if err != nil {
				t.Fatal(err)
			}
			if p.Kind != c.kind {
				t.Fatalf("kind = %q, quero %q", p.Kind, c.kind)
			}
			if !strings.Contains(p.Dockerfile, c.want) {
				t.Fatalf("Dockerfile sem %q:\n%s", c.want, p.Dockerfile)
			}
			if c.kind != "dockerfile" && !strings.Contains(p.Dockerfile, "PORT=3000") {
				t.Fatalf("Dockerfile sem PORT=3000:\n%s", p.Dockerfile)
			}
		})
	}
}

func TestDetectUnknown(t *testing.T) {
	if _, err := Detect(t.TempDir(), 8080); !errors.Is(err, ErrUnknownStack) {
		t.Fatalf("err = %v, quero ErrUnknownStack", err)
	}
}
