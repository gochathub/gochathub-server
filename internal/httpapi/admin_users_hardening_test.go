package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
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

// Enabling an enabled user (or disabling a disabled one) changes nothing, so
// it sends no mail and writes no audit row.
func TestAdminUsersNoopToggle(t *testing.T) {
	e := newAdminEnv(t)
	e.admin.do("PATCH", e.path("alice"), map[string]any{"enabled": true}, 200)
	if n, m := e.auditCount("admin.user.enable"), e.mailTo("alice"); n != 0 || m != 0 {
		t.Fatalf("no-op enable: audit=%d mail=%d, want 0/0", n, m)
	}
	e.admin.do("PATCH", e.path("alice"), map[string]any{"enabled": false}, 200)
	e.admin.do("PATCH", e.path("alice"), map[string]any{"enabled": false}, 200)
	if n, m := e.auditCount("admin.user.disable"), e.mailTo("alice"); n != 1 || m != 1 {
		t.Fatalf("repeat disable: audit=%d mail=%d, want 1/1", n, m)
	}
}

// Admin-set passwords share the signup upper bound (hashing cost).
func TestAdminUsersPasswordMax(t *testing.T) {
	e := newAdminEnv(t)
	long := strings.Repeat("x", 129)
	e.admin.do("PUT", e.path("alice", "/password"), map[string]any{"password": "pw-root", "new_password": long}, 400)
	e.admin.do("PUT", e.path("alice", "/password"), map[string]any{"password": "pw-root", "new_password": long[:128]}, 204)
}

// Concurrent bad re-auths cannot overshoot the failure limit.
func TestAdminUsersReauthThrottleConcurrent(t *testing.T) {
	e := newAdminEnv(t)
	const n = 12
	codes := make(chan int, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{"password": "wrong"})
			req, _ := http.NewRequest("DELETE", e.admin.b+e.path("alice", "/2fa"), bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+e.admin.tk)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(codes)
	got := map[int]int{}
	for c := range codes {
		got[c]++
	}
	if got[401] != 5 || got[429] != n-5 {
		t.Fatalf("status counts %v, want 5x401 and %dx429", got, n-5)
	}
}

// A demoted admin loses admin routes on the very next request.
func TestAdminUsersDemoteIsImmediate(t *testing.T) {
	e := newAdminEnv(t)
	root2 := sessionClient(t, e.admin.b, e.svc, "root2")
	root2.do("GET", "/api/v1/admin/users", nil, 200)
	e.admin.do("PUT", e.path("root2", "/role"), map[string]any{"password": "pw-root", "role": "user"}, 200)
	root2.do("GET", "/api/v1/admin/users", nil, 403)
}

// Audit paging survives rows that share a timestamp.
func TestAdminAuditPageTies(t *testing.T) {
	e := newAdminEnv(t)
	ctx := context.Background()
	for range 3 {
		if err := e.svc.Store.Audit(ctx, e.ids["root"], "tie.test", "user", e.ids["alice"], []byte(`{}`), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.Store.Q.Exec(ctx, `UPDATE audit_log SET created_at = '2026-01-01T00:00:00Z' WHERE action = 'tie.test'`); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	path := "/api/v1/admin/audit?action=tie.test&limit=1"
	for range 5 {
		page := e.admin.do("GET", path, nil, 200)
		for _, it := range page["items"].([]any) {
			seen[it.(map[string]any)["id"].(string)] = true
		}
		nb, _ := page["next_before"].(string)
		nid, _ := page["next_before_id"].(string)
		if nb == "" {
			break
		}
		path = "/api/v1/admin/audit?action=tie.test&limit=1&before=" + url.QueryEscape(nb) + "&before_id=" + nid
	}
	if len(seen) != 3 {
		t.Fatalf("paged %d of 3 tied rows", len(seen))
	}
}

// The CLI path shares the admin guards: last admin and users with history.
func TestCLIUserGuards(t *testing.T) {
	e := newAdminEnv(t)
	ctx := context.Background()
	if err := e.svc.Users.SetEnabled(ctx, "root2", false); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Users.SetEnabled(ctx, "root", false); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("disable last admin: %v, want ErrConflict", err)
	}
	if err := e.svc.Users.DeleteUser(ctx, "root"); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("delete last admin: %v, want ErrConflict", err)
	}
	bob := e.anon.forUser(e.svc, "bob")
	room := bob.str(bob.do("POST", "/api/v1/rooms", map[string]any{"type": "direct", "members": []string{e.ids["alice"]}}, 201), "id")
	bob.do("POST", "/api/v1/rooms/"+room+"/messages", map[string]any{"body": "hi"}, 201)
	if err := e.svc.Users.DeleteUser(ctx, "bob"); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("delete with history: %v, want ErrConflict", err)
	}
	if _, err := e.svc.Store.UserByUsername(ctx, "bob"); err != nil {
		t.Fatalf("bob must survive: %v", err)
	}
}
