package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pquerna/otp/totp"

	"github.com/gochathub/gochathub-server/internal/service"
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

// An unknown room_id is a 404, not an FK-violation 500 — admin and self routes.
func TestNotifModeUnknownRoom(t *testing.T) {
	e := newAdminEnv(t)
	ghost := "01900000-0000-7000-8000-000000000000"
	e.admin.do("POST", e.path("bob", "/notifications"), map[string]any{"room_id": ghost, "mode": "never"}, 404)
	e.admin.do("POST", "/api/v1/users/me/notifications", map[string]any{"room_id": ghost, "mode": "never"}, 404)
}

// A user with message history cannot be hard-deleted (messages.author_id is
// RESTRICT by design); that is a 409 the admin can act on, not a 500.
func TestAdminUsersDeleteWithHistory(t *testing.T) {
	e := newAdminEnv(t)
	bob := e.anon.forUser(e.svc, "bob")
	room := bob.str(bob.do("POST", "/api/v1/rooms", map[string]any{"type": "direct", "members": []string{e.ids["alice"]}}, 201), "id")
	bob.do("POST", "/api/v1/rooms/"+room+"/messages", map[string]any{"body": "hi"}, 201)
	e.admin.do("DELETE", e.path("bob"), rootAuth, 409)
	e.admin.do("GET", e.path("bob"), nil, 200) // still there, nothing half-done
	// a user with no history deletes fine and takes their memberships along
	e.admin.do("DELETE", e.path("alice"), rootAuth, 204)
}

// A refused request (self-demote, short password) must not burn the admin's
// single-use TOTP step.
func TestAdminUsersGuardsBeforeReauth(t *testing.T) {
	e := newAdminEnv(t)
	ctx := context.Background()
	const secret = "JBSWY3DPEHPK3PXP"
	if _, err := e.svc.Store.SetPendingTOTP(ctx, e.ids["root"], secret); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Store.EnableTOTP(ctx, e.ids["root"]); err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	e.svc.Auth.Now = func() time.Time { return clock }
	code, err := totp.GenerateCode(secret, clock)
	if err != nil {
		t.Fatal(err)
	}
	e.admin.do("PUT", e.path("root", "/role"), map[string]any{"password": "pw-root", "code": code, "role": "user"}, 409)
	e.admin.do("PUT", e.path("alice", "/password"), map[string]any{"password": "pw-root", "code": code, "new_password": "short"}, 400)
	e.admin.do("DELETE", e.path("alice", "/2fa"), map[string]any{"password": "pw-root", "code": code}, 204)
}

// The notice mail must not hold the admin's request open.
func TestAdminUsersNoticeIsAsync(t *testing.T) {
	e := newAdminEnv(t)
	release := make(chan struct{})
	e.svc.AdminUsers.Mail = blockingMailer{release}
	start := time.Now()
	e.admin.do("PATCH", e.path("bob"), map[string]any{"enabled": false}, 200)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("request waited %v on the notice mail", d)
	}
	close(release)
	e.svc.AdminUsers.Wait()
}

type blockingMailer struct{ release chan struct{} }

func (b blockingMailer) Enabled(context.Context) bool { return true }
func (b blockingMailer) Send(ctx context.Context, _ service.Mail) error {
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil
}
