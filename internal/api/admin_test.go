package api

import (
	"net/http/httptest"
	"testing"
)

func TestRequiredRole(t *testing.T) {
	cases := []struct{ method, target, want string }{
		{"GET", "/api/apps", "viewer"},
		{"GET", "/api/status", "viewer"},
		{"GET", "/api/apps/loja/logs?tail=10", "viewer"},
		{"GET", "/api/apps/loja/env", "viewer"},
		{"GET", "/api/apps/loja/env?reveal=1", "admin"},
		{"GET", "/api/dbs/pg?reveal=1", "admin"},
		{"GET", "/api/users", "admin"},
		{"POST", "/api/apps/loja/deploy", "deployer"},
		{"POST", "/api/apps/loja/rollback", "deployer"},
		{"POST", "/api/apps/loja/env", "deployer"},
		{"POST", "/api/apps/loja/scale", "deployer"},
		{"POST", "/api/backups", "deployer"},
		{"POST", "/api/backups/restore", "admin"},
		{"POST", "/api/apps/loja/git-auth", "admin"},
		{"POST", "/api/apps/loja/deploy-key", "admin"},
		{"POST", "/api/apps/loja/webhook", "admin"},
		{"POST", "/api/apps/loja/volumes", "admin"},
		{"POST", "/api/dbs", "admin"},
		{"POST", "/api/users", "admin"},
		{"POST", "/api/rotate-key", "admin"},
		{"DELETE", "/api/apps/loja", "admin"},
		{"DELETE", "/api/dbs/pg", "admin"},
		{"POST", "/api/unlock", "viewer"},
	}
	for _, c := range cases {
		if got := requiredRole(httptest.NewRequest(c.method, c.target, nil)); got != c.want {
			t.Errorf("%s %s: papel %q, quero %q", c.method, c.target, got, c.want)
		}
	}
}
