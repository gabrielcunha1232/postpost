package envfile

import (
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	in := "\ufeff# comentário\n" +
		"export JWT_SECRET=\"segredo#123\"\n" +
		"NOME=Mini PaaS  # fim\n" +
		"\n" +
		"VAZIA=\n" +
		"URL='postgres://u:p@h/db?x=1'\n"
	keys, vars, err := Parse(strings.NewReader(in), true)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"JWT_SECRET", "NOME", "VAZIA", "URL"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys = %v, quero %v", keys, want)
	}
	want := map[string]string{"JWT_SECRET": "segredo#123", "NOME": "Mini PaaS", "VAZIA": "", "URL": "postgres://u:p@h/db?x=1"}
	if !reflect.DeepEqual(vars, want) {
		t.Fatalf("vars = %v", vars)
	}
}

func TestStrictVersusLenient(t *testing.T) {
	in := "A=1\nSO_A_CHAVE\nisso não é variável\nB=2\n"
	if _, _, err := Parse(strings.NewReader(in), true); err == nil || !strings.Contains(err.Error(), "linha 2") {
		t.Fatalf("strict: err = %v, quero erro na linha 2", err)
	}
	keys, _, err := Parse(strings.NewReader(in), false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"A", "SO_A_CHAVE", "B"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("lenient: keys = %v, quero %v", keys, want)
	}
}
