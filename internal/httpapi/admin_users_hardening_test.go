package httpapi_test

import (
	"context"
	"testing"
)

// Admin actions record the client IP in the audit log.
func TestAdminUsersAuditIP(t *testing.T) {
	e := newAdminEnv(t)
	e.admin.do("PATCH", e.path("bob"), map[string]any{"enabled": false}, 200)
	e.admin.do("PUT", e.path("alice", "/role"), map[string]any{"password": "nope", "role": "moderator"}, 401)
	e.admin.do("PUT", e.path("alice", "/role"), map[string]any{"password": "pw-root", "role": "moderator"}, 200)
	var missing int
	if err := e.svc.Store.Q.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log WHERE action LIKE 'admin.%' AND ip_address IS NULL`).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if missing != 0 {
		t.Fatalf("%d admin audit rows without an IP", missing)
	}
}

// Repeated bad re-auth locks the admin out of destructive actions (429), even
// with the right password, until the window passes.
func TestAdminUsersReauthThrottle(t *testing.T) {
	e := newAdminEnv(t)
	for range 5 {
		e.admin.do("DELETE", e.path("alice", "/2fa"), map[string]any{"password": "wrong"}, 401)
	}
	e.admin.do("DELETE", e.path("alice", "/2fa"), rootAuth, 429)
	// non-reauth actions stay available
	e.admin.do("PATCH", e.path("alice"), map[string]any{"enabled": false}, 200)
}
