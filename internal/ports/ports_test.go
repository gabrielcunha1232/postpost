package ports

import (
	"reflect"
	"testing"
)

func TestParseSS(t *testing.T) {
	out := `LISTEN 0      4096       127.0.0.53%lo:53         0.0.0.0:*    users:(("systemd-resolve",pid=512,fd=15))
LISTEN 0      128              0.0.0.0:22         0.0.0.0:*    users:(("sshd",pid=812,fd=3))
LISTEN 0      4096           127.0.0.1:8081       0.0.0.0:*    users:(("minipaas",pid=900,fd=7))
LISTEN 0      4096                   *:443              *:*    users:(("minipaas",pid=900,fd=9))
LISTEN 0      128                 [::]:22            [::]:*    users:(("sshd",pid=812,fd=4))
UNCONN 0      0                0.0.0.0:68         0.0.0.0:*
`
	want := []Listener{
		{"127.0.0.53", 53, "systemd-resolve (pid 512)"},
		{"0.0.0.0", 22, "sshd (pid 812)"},
		{"127.0.0.1", 8081, "minipaas (pid 900)"},
		{"*", 443, "minipaas (pid 900)"},
		{"::", 22, "sshd (pid 812)"},
	}
	if got := parseSS(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParseNetstatWindows(t *testing.T) {
	out := "\r\nConexões ativas\r\n\r\n  Proto  Endereço local         Endereço externo       Estado          PID\r\n" +
		"  TCP    0.0.0.0:135            0.0.0.0:0              LISTENING       1304\r\n" +
		"  TCP    127.0.0.1:8081         0.0.0.0:0              LISTENING       22964\r\n" +
		"  TCP    192.168.0.5:51000      20.1.2.3:443           ESTABLISHED     4000\r\n" +
		"  TCP    [::]:445               [::]:0                 LISTENING       4\r\n" +
		"  UDP    0.0.0.0:5353           *:*                                    2000\r\n"
	want := []Listener{{"0.0.0.0", 135, "pid 1304"}, {"127.0.0.1", 8081, "pid 22964"}, {"::", 445, "pid 4"}}
	if got := parseNetstatWindows(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestScope(t *testing.T) {
	for addr, want := range map[string]string{"127.0.0.1": "local", "::1": "local", "127.0.0.53": "local", "0.0.0.0": "exposta", "::": "exposta", "*": "exposta", "203.0.113.4": "exposta"} {
		if got := Scope(addr); got != want {
			t.Errorf("Scope(%q) = %q, quero %q", addr, got, want)
		}
	}
}

func TestParseProcNet(t *testing.T) {
	content := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:1F91 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
   1: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 2 1 0 100 0 0 10 0
   2: 0100007F:C350 0100007F:1F91 01 00000000:00000000 00:00000000 00000000     0        0 3 1 0 100 0 0 10 0
   3: 00000000000000000000000000000000:01BB 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4 1 0 100 0 0 10 0
   4: 00000000000000000000000001000000:0050 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 5 1 0 100 0 0 10 0
`
	want := []Listener{{"127.0.0.1", 8081, ""}, {"0.0.0.0", 22, ""}, {"::", 443, ""}, {"::1", 80, ""}}
	if got := parseProcNet(content); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}
