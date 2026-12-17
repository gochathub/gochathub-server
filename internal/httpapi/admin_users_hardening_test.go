package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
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

// Revoking sessions must also end sockets that are already open.
func TestAdminUsersDropOpenSockets(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(e *adminEnv)
	}{
		{"disable", func(e *adminEnv) { e.admin.do("PATCH", e.path("bob"), map[string]any{"enabled": false}, 200) }},
		{"password", func(e *adminEnv) {
			e.admin.do("PUT", e.path("bob", "/password"), map[string]any{"password": "pw-root", "new_password": "new-password-1"}, 204)
		}},
		{"delete", func(e *adminEnv) { e.admin.do("DELETE", e.path("bob"), rootAuth, 204) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAdminEnv(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tok, _, err := e.svc.Auth.Login(ctx, "bob", "pw-bob", "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.anon.b, "http")+"/api/v1/ws", &websocket.DialOptions{
				HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			if _, _, err := conn.Read(ctx); err != nil { // "connected"
				t.Fatal(err)
			}
			tc.act(e)
			if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
				t.Fatalf("socket still open after %s (read err=%v, ctx=%v)", tc.name, err, ctx.Err())
			}
		})
	}
}
