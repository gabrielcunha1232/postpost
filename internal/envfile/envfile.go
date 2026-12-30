package envfile

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"
)

var keyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func Parse(r io.Reader, strict bool) (keys []string, vars map[string]string, err error) {
	vars = map[string]string{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, hasValue := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !keyRe.MatchString(k) || (strict && !hasValue) {
			if strict {
				return nil, nil, fmt.Errorf("linha %d: esperava CHAVE=valor", n)
			}
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		if _, seen := vars[k]; !seen {
			keys = append(keys, k)
		}
		vars[k] = v
	}
	return keys, vars, sc.Err()
}
