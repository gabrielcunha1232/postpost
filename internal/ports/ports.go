package ports

import (
	"context"
	"encoding/hex"
	"net"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

type Listener struct {
	Address string
	Port    int
	Process string
}

func Scope(address string) string {
	switch address {
	case "", "*", "0.0.0.0", "::":
		return "exposta"
	}
	if ip := net.ParseIP(address); ip != nil && ip.IsLoopback() {
		return "local"
	}
	return "exposta"
}

func Listening(ctx context.Context) ([]Listener, error) {
	if runtime.GOOS == "windows" {
		out, err := exec.CommandContext(ctx, "netstat", "-ano").Output()
		if err != nil {
			return nil, err
		}
		return dedup(parseNetstatWindows(string(out))), nil
	}
	if out, err := exec.CommandContext(ctx, "ss", "-H", "-tlnp").Output(); err == nil {
		return dedup(parseSS(string(out))), nil
	}
	v4, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return nil, err
	}
	v6, _ := os.ReadFile("/proc/net/tcp6")
	return dedup(append(parseProcNet(string(v4)), parseProcNet(string(v6))...)), nil
}

func parseProcNet(content string) []Listener {
	var list []Listener
	for _, line := range strings.Split(content, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[3] != "0A" {
			continue
		}
		addrHex, portHex, ok := strings.Cut(f[1], ":")
		if !ok {
			continue
		}
		raw, err := hex.DecodeString(addrHex)
		port, perr := strconv.ParseUint(portHex, 16, 16)
		if err != nil || perr != nil || (len(raw) != 4 && len(raw) != 16) {
			continue
		}
		for i := 0; i+4 <= len(raw); i += 4 {
			raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
		}
		list = append(list, Listener{Address: net.IP(raw).String(), Port: int(port)})
	}
	return list
}

func splitAddr(s string) (string, int, bool) {
	i := strings.LastIndex(s, ":")
	if i < 0 {
		return "", 0, false
	}
	port, err := strconv.Atoi(s[i+1:])
	if err != nil {
		return "", 0, false
	}
	addr := strings.Trim(s[:i], "[]")
	if j := strings.Index(addr, "%"); j >= 0 {
		addr = addr[:j]
	}
	return addr, port, true
}

var ssProcRe = regexp.MustCompile(`\(\("([^"]+)",pid=(\d+)`)

func parseSS(out string) []Listener {
	var list []Listener
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != "LISTEN" {
			continue
		}
		addr, port, ok := splitAddr(f[3])
		if !ok {
			continue
		}
		l := Listener{Address: addr, Port: port}
		if m := ssProcRe.FindStringSubmatch(line); m != nil {
			l.Process = m[1] + " (pid " + m[2] + ")"
		}
		list = append(list, l)
	}
	return list
}

func parseNetstatWindows(out string) []Listener {
	var list []Listener
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != "TCP" || f[3] != "LISTENING" {
			continue
		}
		addr, port, ok := splitAddr(f[1])
		if !ok {
			continue
		}
		list = append(list, Listener{Address: addr, Port: port, Process: "pid " + f[4]})
	}
	return list
}

func dedup(list []Listener) []Listener {
	seen := map[string]bool{}
	var out []Listener
	for _, l := range list {
		key := l.Address + "|" + strconv.Itoa(l.Port)
		if !seen[key] {
			seen[key] = true
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].Address < out[j].Address
	})
	return out
}
