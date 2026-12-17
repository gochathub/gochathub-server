package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/gochathub/gochathub-server/internal/service"
)

type adminEnv struct {
	t     *testing.T
	svc   *service.App
	anon  *client
	admin *client // session bearer of "root"
	mail  *fakeMailer
	ids   map[string]string
}

// sessionClient logs in through the service so the bearer is a browser-style
// session, not an API token (admin user routes accept sessions only).
func sessionClient(t *testing.T, base string, svc *service.App, name string) *client {
	t.Helper()
	tok, _, err := svc.Auth.Login(context.Background(), name, "pw-"+name, "test", nil)
	if err != nil {
		t.Fatalf("login %s: %v", name, err)
	}
	return &client{t: t, b: base, tk: tok}
}

func newAdminEnv(t *testing.T) *adminEnv {
	t.Helper()
	ts, svc := newServer(t, testURL(t), nil)
	ctx := context.Background()
	e := &adminEnv{t: t, svc: svc, anon: &client{t: t, b: ts.URL}, mail: &fakeMailer{}, ids: map[string]string{}}
	svc.AdminUsers.Mail = e.mail
	for _, u := range []struct{ name, role string }{
		{"root", "admin"}, {"root2", "admin"}, {"mod", "moderator"}, {"alice", "user"}, {"bob", "user"},
	} {
		row, err := svc.Users.CreateUser(ctx, u.name, u.name+" D", u.name+"@test.invalid", "pw-"+u.name, u.role)
		if err != nil {
			t.Fatal(err)
		}
		e.ids[u.name] = row.ID
	}
	e.admin = sessionClient(t, ts.URL, svc, "root")
	return e
}

func (e *adminEnv) path(name string, suffix ...string) string {
	return "/api/v1/admin/users/" + e.ids[name] + strings.Join(suffix, "")
}

func (e *adminEnv) auditCount(action string) int {
	e.t.Helper()
	e.svc.AdminUsers.Wait() // notice mails run in the background
	var n int
	if err := e.svc.Store.Q.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log WHERE action = $1`, action).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *adminEnv) mailTo(name string) int {
	e.svc.AdminUsers.Wait()
	e.mail.mu.Lock()
	defer e.mail.mu.Unlock()
	n := 0
	for _, m := range e.mail.sent {
		if m.To == name+"@test.invalid" {
			n++
		}
	}
	return n
}

var rootAuth = map[string]any{"password": "pw-root"}

func TestAdminUsersBoundary(t *testing.T) {
	e := newAdminEnv(t)
	base := e.anon.b
	token := e.anon.forUser(e.svc, "root") // admin, but an API token
	routes := []struct{ method, path string }{
		{"GET", "/api/v1/admin/users"},
		{"GET", e.path("alice")},
		{"PATCH", e.path("alice")},
		{"DELETE", e.path("alice")},
		{"PUT", e.path("alice", "/role")},
		{"PUT", e.path("alice", "/password")},
		{"DELETE", e.path("alice", "/2fa")},
		{"DELETE", e.path("alice", "/passkeys")},
		{"POST", e.path("alice", "/notifications")},
		{"DELETE", e.path("alice", "/email-digest")},
		{"GET", "/api/v1/admin/audit"},
	}
	for _, r := range routes {
		e.anon.do(r.method, r.path, nil, 401)
		for _, who := range []string{"alice", "mod"} {
			sessionClient(t, base, e.svc, who).do(r.method, r.path, map[string]any{}, 403)
		}
		token.do(r.method, r.path, map[string]any{}, 403)
	}
	// nothing above may have changed state
	if n := e.auditCount("admin.user.delete"); n != 0 {
		t.Fatalf("forbidden delete audited %d", n)
	}
}

func TestAdminUsersListAndGet(t *testing.T) {
	e := newAdminEnv(t)
	// shadow accounts stay out of the list and look nonexistent
	if _, err := e.svc.Users.CreateUser(context.Background(), "ghost", "Ghost", "ghost@test.invalid", "pw-ghost", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Store.Q.Exec(context.Background(), `UPDATE users SET password_hash = '!' WHERE username = 'ghost'`); err != nil {
		t.Fatal(err)
	}
	var ghostID string
	_ = e.svc.Store.Q.QueryRow(context.Background(), `SELECT id::text FROM users WHERE username='ghost'`).Scan(&ghostID)

	page := e.admin.do("GET", "/api/v1/admin/users?limit=2", nil, 200)
	if int(page["total"].(float64)) != 5 || len(page["items"].([]any)) != 2 {
		t.Fatalf("page: %v", page)
	}
	rest := e.admin.do("GET", "/api/v1/admin/users?limit=2&offset=4", nil, 200)
	if len(rest["items"].([]any)) != 1 {
		t.Fatalf("offset page: %v", rest)
	}
	found := e.admin.do("GET", "/api/v1/admin/users?q=ALIC", nil, 200)
	if int(found["total"].(float64)) != 1 {
		t.Fatalf("search: %v", found)
	}
	if n := e.admin.do("GET", "/api/v1/admin/users?q=%25", nil, 200)["total"].(float64); n != 0 { // % is literal, not a wildcard
		t.Fatalf("wildcard leaked: %v", n)
	}
	e.admin.do("GET", "/api/v1/admin/users/"+ghostID, nil, 404)
	e.admin.do("PUT", "/api/v1/admin/users/"+ghostID+"/password", map[string]any{"password": "pw-root", "new_password": "longenough1"}, 404)

	d := e.admin.do("GET", e.path("alice"), nil, 200)
	if d["username"] != "alice" || d["totp_enabled"] != false || d["passkey_count"].(float64) != 0 {
		t.Fatalf("detail: %v", d)
	}
	// the contract says arrays: a user with no preferences must get [], not null
	if modes, ok := d["notif_modes"].([]any); !ok || len(modes) != 0 {
		t.Fatalf("notif_modes = %#v, want empty array", d["notif_modes"])
	}
}

func TestAdminUsersGuards(t *testing.T) {
	e := newAdminEnv(t)
	// self-protection
	e.admin.do("PATCH", e.path("root"), map[string]any{"enabled": false}, 409)
	e.admin.do("DELETE", e.path("root"), rootAuth, 409)
	e.admin.do("PUT", e.path("root", "/role"), map[string]any{"password": "pw-root", "role": "user"}, 409)

	// root and root2 are both admins; promote bob and race two demotions of
	// each other's accounts down to the last admin
	e.admin.do("PUT", e.path("root2", "/role"), map[string]any{"password": "pw-root", "role": "user"}, 200)
	e.admin.do("PUT", e.path("bob", "/role"), map[string]any{"password": "pw-root", "role": "admin"}, 200)
	bob := sessionClient(t, e.anon.b, e.svc, "bob")

	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, r := range []struct {
		c      *client
		target string
		pw     string
	}{{e.admin, "bob", "pw-root"}, {bob, "root", "pw-bob"}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = statusOf(t, r.c, "PUT", e.path(r.target, "/role"), map[string]any{"password": r.pw, "role": "user"})
		}()
	}
	wg.Wait()
	if !(codes[0] == 200 && codes[1] == 409) && !(codes[0] == 409 && codes[1] == 200) {
		t.Fatalf("concurrent demotions: %v (want one 200, one 409)", codes)
	}
	var admins int
	_ = e.svc.Store.Q.QueryRow(context.Background(), `SELECT count(*) FROM users WHERE role='admin' AND enabled`).Scan(&admins)
	if admins != 1 {
		t.Fatalf("admins left: %d", admins)
	}
}

// statusOf returns the HTTP status without asserting it (safe off the test goroutine).
func statusOf(t *testing.T, c *client, method, path string, body any) int {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(method, c.b+path, bytes.NewReader(raw))
	if err != nil {
		t.Error(err)
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+c.tk)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0
	}
	res.Body.Close()
	return res.StatusCode
}

func TestAdminUsersReauthAndEffects(t *testing.T) {
	e := newAdminEnv(t)
	alice := sessionClient(t, e.anon.b, e.svc, "alice")
	alice.do("GET", "/api/v1/users/me", nil, 200)

	// wrong / missing admin password: 401, audited, nothing changed
	e.admin.do("PUT", e.path("alice", "/role"), map[string]any{"password": "nope", "role": "moderator"}, 401)
	e.admin.do("PUT", e.path("alice", "/password"), map[string]any{"new_password": "brand-new-pw"}, 401)
	if n := e.auditCount("admin.reauth_failed"); n != 2 {
		t.Fatalf("reauth_failed audited %d", n)
	}
	if got := e.admin.do("GET", e.path("alice"), nil, 200)["role"]; got != "user" {
		t.Fatalf("role changed without reauth: %v", got)
	}

	// validation
	e.admin.do("PUT", e.path("alice", "/role"), map[string]any{"password": "pw-root", "role": "bot"}, 400)
	e.admin.do("PUT", e.path("alice", "/password"), map[string]any{"password": "pw-root", "new_password": "short"}, 400)

	// role change: audited with before/after, user emailed
	got := e.admin.do("PUT", e.path("alice", "/role"), map[string]any{"password": "pw-root", "role": "moderator"}, 200)
	if got["role"] != "moderator" || e.auditCount("admin.user.role") != 1 || e.mailTo("alice") != 1 {
		t.Fatalf("role change: %v audit=%d mail=%d", got, e.auditCount("admin.user.role"), e.mailTo("alice"))
	}

	// password reset kills the user's sessions; new password works; mail never carries it
	e.admin.do("PUT", e.path("alice", "/password"), map[string]any{"password": "pw-root", "new_password": "brand-new-pw"}, 204)
	alice.do("GET", "/api/v1/users/me", nil, 401)
	if _, _, err := e.svc.Auth.Login(context.Background(), "alice", "brand-new-pw", "t", nil); err != nil {
		t.Fatalf("login with admin-set password: %v", err)
	}
	e.svc.AdminUsers.Wait()
	e.mail.mu.Lock()
	for _, m := range e.mail.sent {
		if strings.Contains(m.Body, "brand-new-pw") {
			t.Fatal("password leaked into notice mail")
		}
	}
	e.mail.mu.Unlock()

	// disable revokes sessions (no reauth) and blocks login; enable restores
	bob := sessionClient(t, e.anon.b, e.svc, "bob")
	e.admin.do("PATCH", e.path("bob"), map[string]any{"enabled": false}, 200)
	bob.do("GET", "/api/v1/users/me", nil, 401)
	e.admin.do("PATCH", e.path("bob"), map[string]any{"enabled": true}, 200)
	e.admin.do("PATCH", e.path("bob"), map[string]any{}, 400)

	// notification edit + digest disable are audited and emailed; mail failure never blocks
	before := e.mailTo("bob")
	e.admin.do("POST", e.path("bob", "/notifications"), map[string]any{"mode": "never"}, 204)
	e.admin.do("POST", e.path("bob", "/notifications"), map[string]any{"mode": "loud"}, 400)
	if e.mailTo("bob") != before+1 || e.auditCount("admin.user.notif_set") != 1 {
		t.Fatal("notification edit not audited/emailed")
	}
	if modes := e.admin.do("GET", e.path("bob"), nil, 200)["notif_modes"].([]any); len(modes) != 1 {
		t.Fatalf("modes: %v", modes)
	}
	e.mail.fail = true
	e.admin.do("POST", e.path("bob", "/notifications"), map[string]any{"mode": "all"}, 204)
	if e.auditCount("admin.notice_failed") != 1 {
		t.Fatal("failed notice not audited")
	}

	// 2FA / passkey reset on a user without either is a harmless no-op
	e.admin.do("DELETE", e.path("bob", "/2fa"), rootAuth, 204)
	if r := e.admin.do("DELETE", e.path("bob", "/passkeys"), rootAuth, 200); r["removed"].(float64) != 0 {
		t.Fatalf("passkeys: %v", r)
	}

	// delete: gone, audited with the username (row no longer exists)
	e.admin.do("DELETE", e.path("bob"), rootAuth, 204)
	e.admin.do("GET", e.path("bob"), nil, 404)
	if e.auditCount("admin.user.delete") != 1 {
		t.Fatal("delete not audited")
	}

	// audit viewer: filter + keyset paging
	page := e.admin.do("GET", "/api/v1/admin/audit?action=admin.user.role&limit=1", nil, 200)
	items := page["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["actor"].(map[string]any)["username"] != "root" {
		t.Fatalf("audit page: %v", page)
	}
	all := e.admin.do("GET", "/api/v1/admin/audit?limit=2", nil, 200)
	if all["next_before"] == nil {
		t.Fatal("expected next_before")
	}
	e.admin.do("GET", "/api/v1/admin/audit?before=garbage", nil, 400)
}

func TestAdminUsersReauthNeedsTOTP(t *testing.T) {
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
	body := func(code string) map[string]any {
		return map[string]any{"password": "pw-root", "code": code}
	}
	e.admin.do("DELETE", e.path("alice", "/2fa"), body(""), 401)
	e.admin.do("DELETE", e.path("alice", "/2fa"), body("000000"), 401)
	code, err := totp.GenerateCode(secret, clock)
	if err != nil {
		t.Fatal(err)
	}
	e.admin.do("DELETE", e.path("alice", "/2fa"), body(code), 204)
	e.admin.do("DELETE", e.path("alice", "/2fa"), body(code), 401) // a TOTP step is single-use
}
