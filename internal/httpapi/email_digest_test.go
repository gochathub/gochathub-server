package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/gochathub/gochathub-server/internal/mail"
	"github.com/gochathub/gochathub-server/internal/service"
)

// fakePostmark answers POST /email and GET /messages/outbound/{id}/details.
type fakePostmark struct {
	mu     sync.Mutex
	sent   []map[string]any
	events map[string]string // message id -> JSON array for MessageEvents
	fail   *[3]any           // next send: {http status, ErrorCode, message}
}

func (f *fakePostmark) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodPost && r.URL.Path == "/email" {
		if f.fail != nil {
			st, code, msg := f.fail[0].(int), f.fail[1].(int), f.fail[2].(string)
			f.fail = nil
			w.WriteHeader(st)
			fmt.Fprintf(w, `{"ErrorCode":%d,"Message":%q}`, code, msg)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.sent = append(f.sent, body)
		fmt.Fprintf(w, `{"ErrorCode":0,"Message":"OK","MessageID":"mid-%d"}`, len(f.sent))
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/messages/outbound/"), "/details")
	ev := f.events[id]
	if ev == "" {
		ev = "[]"
	}
	fmt.Fprintf(w, `{"MessageEvents":%s}`, ev)
}

func (f *fakePostmark) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func (f *fakePostmark) last() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[len(f.sent)-1]
}

func (f *fakePostmark) setEvents(id, json string) {
	f.mu.Lock()
	f.events[id] = json
	f.mu.Unlock()
}

type digestEnv struct {
	t                  *testing.T
	svc                *service.App
	pm                 *fakePostmark
	admin, alice, bob  *client
	aliceID, bobID, dm string
	seen               bool // keep alice's last_seen_at as the test set it
}

// newDigestEnv: server with Postmark (fake) active, an admin, alice (opted in
// and confirmed, delay 5 min) and bob who DMs her.
func newDigestEnv(t *testing.T) *digestEnv {
	t.Helper()
	ts, svc := newServer(t, testURL(t), nil)
	seedUsers(t, svc, "dgalice", "dgbob")
	if _, err := svc.Users.CreateUser(context.Background(), "dgroot", "Root", "dgroot@test.invalid", "pw-root", "admin"); err != nil {
		t.Fatal(err)
	}
	base := &client{t: t, b: ts.URL}
	e := &digestEnv{t: t, svc: svc, pm: &fakePostmark{events: map[string]string{}},
		admin: base.forUser(svc, "dgroot"), alice: base.forUser(svc, "dgalice"), bob: base.forUser(svc, "dgbob")}
	e.aliceID = e.alice.str(e.alice.do("GET", "/api/v1/users/me", nil, 200), "id")
	e.bobID = e.bob.str(e.bob.do("GET", "/api/v1/users/me", nil, 200), "id")

	pmSrv := httptest.NewServer(http.HandlerFunc(e.pm.handler))
	t.Cleanup(pmSrv.Close)
	svc.BaseOrigin = "https://chat.test"
	svc.MailCfg.Key = service.NewSecretsKey("test-key")
	svc.MailCfg.NewSender = func(p string, v map[string]string) (service.Mailer, error) {
		return &mail.Postmark{Token: v["server_token"], From: v["from"], Stream: v["message_stream"], BaseURL: pmSrv.URL}, nil
	}
	e.admin.do("PUT", "/api/v1/admin/mail-settings/postmark", map[string]any{
		"values": map[string]string{"server_token": "tok", "from": "Chat <chat@example.test>"}, "activate": true}, 200)

	e.enable(e.alice)
	e.dm = e.alice.str(e.bob.do("POST", "/api/v1/rooms", map[string]any{"type": "direct", "members": []string{e.aliceID}}, 201), "id")
	return e
}

var tokenRe = regexp.MustCompile(`#token=([A-Za-z0-9_-]+)`)

// enable turns digests on for c's user and confirms the emailed link.
func (e *digestEnv) enable(c *client) {
	e.t.Helper()
	before := e.pm.count()
	v := c.do("PUT", "/api/v1/users/me/email-digest", map[string]any{"delay_minutes": 5}, 200)
	if v["confirmed"] != false || e.pm.count() != before+1 {
		e.t.Fatalf("enable: view=%v mails=%d->%d", v, before, e.pm.count())
	}
	m := tokenRe.FindStringSubmatch(e.pm.last()["TextBody"].(string))
	if m == nil {
		e.t.Fatalf("no token in confirmation: %v", e.pm.last()["TextBody"])
	}
	c.do("POST", "/api/v1/email-digest/confirm", map[string]string{"token": m[1]}, 204)
}

func (e *digestEnv) sql(q string, args ...any) {
	e.t.Helper()
	if _, err := e.svc.Store.Q.Exec(context.Background(), q, args...); err != nil {
		e.t.Fatalf("sql %q: %v", q, err)
	}
}

// post sends a DM message from bob as if it were `age` old.
func (e *digestEnv) post(body, age string) string {
	e.t.Helper()
	id := e.bob.str(e.bob.do("POST", "/api/v1/rooms/"+e.dm+"/messages", map[string]any{"body": body}, 201), "id")
	e.sql(`UPDATE messages SET created_at = now() - $2::interval WHERE id = $1`, id, age)
	return id
}

// backdateConfirm lets older messages qualify (the backlog floor is confirmed_at).
func (e *digestEnv) backdateConfirm() {
	e.sql(`UPDATE email_digest_settings SET confirmed_at = now() - interval '5 hours'`)
}

// tick runs the worker with alice idle (her own API calls stamp last_seen_at,
// and a user seen within 5 minutes is never mailed) unless the test pins seen.
func (e *digestEnv) tick() {
	if !e.seen {
		e.sql(`UPDATE users SET last_seen_at = now() - interval '10 minutes' WHERE id = $1`, e.aliceID)
	}
	e.svc.Digest.Tick(context.Background())
}

// alerts returns the bodies the mail-alert bot posted.
func (e *digestEnv) alerts() []string {
	e.t.Helper()
	rows, err := e.svc.Store.Q.Query(context.Background(),
		`SELECT m.body FROM messages m JOIN users u ON u.id = m.author_id WHERE u.username = 'bot-mail-alerts' ORDER BY m.created_at`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func (e *digestEnv) digestStatus() string {
	e.t.Helper()
	var s string
	if err := e.svc.Store.Q.QueryRow(context.Background(),
		`SELECT status FROM email_digests WHERE kind = 'digest' ORDER BY sent_at DESC LIMIT 1`).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func TestEmailDigestSettingsAndConfirm(t *testing.T) {
	ts, svc := newServer(t, testURL(t), nil)
	seedUsers(t, svc, "dgone", "dgtwo")
	base := &client{t: t, b: ts.URL}
	one, two := base.forUser(svc, "dgone"), base.forUser(svc, "dgtwo")
	const path = "/api/v1/users/me/email-digest"

	base.do("GET", path, nil, 401)
	base.do("POST", "/api/v1/email-digest/confirm", map[string]string{"token": "nope"}, 404)
	if v := one.do("GET", path, nil, 200); v["available"] != false || v["delay_minutes"] != nil {
		t.Fatalf("fresh view: %v", v)
	}
	one.do("PUT", path, map[string]any{"delay_minutes": 5}, 503) // no Postmark yet

	e := newDigestEnv(t)
	if v := e.alice.do("GET", path, nil, 200); v["available"] != true || v["confirmed"] != true || v["delay_minutes"] != float64(5) {
		t.Fatalf("alice view: %v", v)
	}
	// stream, tag, metadata and tracking on the confirmation mail
	conf := e.pm.sent[0]
	if conf["MessageStream"] != "chat-digests" || conf["Tag"] != "confirm" || conf["TrackOpens"] != false || conf["TrackLinks"] != "None" {
		t.Fatalf("confirmation mail: %v", conf)
	}
	if conf["To"] != "dgalice@test.invalid" {
		t.Fatalf("confirmation sent to %v", conf["To"])
	}

	// delay validation; changing the delay of a confirmed setting sends no mail
	e.alice.do("PUT", path, map[string]any{"delay_minutes": 7}, 400)
	n := e.pm.count()
	if v := e.alice.do("PUT", path, map[string]any{"delay_minutes": 30}, 200); v["confirmed"] != true || v["delay_minutes"] != float64(30) || e.pm.count() != n {
		t.Fatalf("delay change: %v mails %d->%d", v, n, e.pm.count())
	}

	// confirmation tokens are single use and bound to their user
	e.pm.mu.Lock()
	e.pm.mu.Unlock()
	cl := e.admin
	cl.do("PUT", path, map[string]any{"delay_minutes": 15}, 200) // admin has an email
	tok := tokenRe.FindStringSubmatch(e.pm.last()["TextBody"].(string))[1]
	cl.do("POST", "/api/v1/email-digest/confirm", map[string]string{"token": tok}, 204)
	cl.do("POST", "/api/v1/email-digest/confirm", map[string]string{"token": tok}, 404)
	if v := e.bob.do("GET", path, nil, 200); v["confirmed"] != false || v["delay_minutes"] != nil {
		t.Fatalf("bob must be unaffected: %v", v)
	}

	// turning off removes the row; re-enabling needs a fresh confirmation
	e.alice.do("PUT", path, map[string]any{"delay_minutes": nil}, 200)
	if v := e.alice.do("GET", path, nil, 200); v["delay_minutes"] != nil {
		t.Fatalf("off: %v", v)
	}

	// 3 confirmation mails per hour per user
	for i := 0; i < 3; i++ {
		e.bob.do("PUT", path, map[string]any{"delay_minutes": 5}, 200)
	}
	e.bob.do("PUT", path, map[string]any{"delay_minutes": 5}, 429)
	two.do("PUT", path, map[string]any{"delay_minutes": 5}, 503)
}

func TestEmailDigestSend(t *testing.T) {
	e := newDigestEnv(t)
	e.backdateConfirm()

	// not yet old enough for the 5 minute delay
	e.post("secret-body-text", "1 minute")
	e.tick()
	if e.pm.count() != 1 { // only the confirmation mail
		t.Fatalf("mailed too early: %d", e.pm.count())
	}

	// old enough: one digest, identifiers and names only, never the message text
	e.sql(`UPDATE messages SET created_at = now() - interval '10 minutes'`)
	e.tick()
	if e.pm.count() != 2 {
		t.Fatalf("want one digest, mails=%d", e.pm.count())
	}
	d := e.pm.last()
	body := d["TextBody"].(string)
	if d["To"] != "dgalice@test.invalid" || d["Tag"] != "digest" || d["MessageStream"] != "chat-digests" ||
		d["Subject"] != "Unread message from dgbob displayed" ||
		!strings.Contains(body, "https://chat.test/chat/"+e.dm+"/") || strings.Contains(body, "secret-body-text") {
		t.Fatalf("digest mail: %v", d)
	}
	if d["Metadata"].(map[string]any)["digest_id"] == "" {
		t.Fatalf("metadata: %v", d["Metadata"])
	}

	// covered by that digest: no repeat
	e.tick()
	if e.pm.count() != 2 {
		t.Fatalf("repeat digest: %d", e.pm.count())
	}

	// cooldown: a new message 30 min after the digest waits
	e.sql(`UPDATE email_digests SET sent_at = now() - interval '30 minutes' WHERE kind = 'digest'`)
	e.sql(`UPDATE messages SET created_at = now() - interval '40 minutes'`)
	e.post("again", "10 minutes")
	e.tick()
	if e.pm.count() != 2 {
		t.Fatalf("cooldown ignored: %d", e.pm.count())
	}
	// reading in the room resets the cooldown
	e.alice.do("POST", "/api/v1/rooms/"+e.dm+"/read", map[string]any{"message_id": e.latestMessage()}, 204)
	e.post("after read", "6 minutes")
	e.tick()
	if e.pm.count() != 3 {
		t.Fatalf("read did not reset cooldown: %d", e.pm.count())
	}

	// recently seen users are left alone
	e.sql(`UPDATE email_digests SET sent_at = now() - interval '3 hours' WHERE kind = 'digest'`)
	e.sql(`UPDATE messages SET created_at = now() - interval '4 hours'`)
	e.post("seen", "10 minutes")
	e.sql(`UPDATE users SET last_seen_at = now() WHERE id = $1`, e.aliceID)
	e.seen = true
	e.tick()
	e.seen = false
	if e.pm.count() != 3 {
		t.Fatalf("mailed a user seen a moment ago: %d", e.pm.count())
	}
	e.tick() // idle again

	if e.pm.count() != 4 {
		t.Fatalf("not mailed once idle: %d", e.pm.count())
	}
}

func (e *digestEnv) latestMessage() string {
	e.t.Helper()
	var id string
	if err := e.svc.Store.Q.QueryRow(context.Background(),
		`SELECT id::text FROM messages WHERE room_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, e.dm).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// Push policy applies: a group message without @mention is not mailed under
// the default mode, is under "all", and never under "never".
func TestEmailDigestPolicy(t *testing.T) {
	e := newDigestEnv(t)
	e.backdateConfirm()
	group := e.bob.str(e.bob.do("POST", "/api/v1/rooms", map[string]any{
		"type": "group_direct", "name": "team", "members": []string{e.aliceID}}, 201), "id")
	post := func() {
		id := e.bob.str(e.bob.do("POST", "/api/v1/rooms/"+group+"/messages", map[string]any{"body": "hello group"}, 201), "id")
		e.sql(`UPDATE messages SET created_at = now() - interval '10 minutes' WHERE id = $1`, id)
	}
	post()
	e.tick()
	if e.pm.count() != 1 {
		t.Fatalf("default mode mailed an unmentioned group message: %d", e.pm.count())
	}
	e.alice.do("POST", "/api/v1/users/me/notifications", map[string]any{"mode": "all"}, 204)
	e.tick()
	if e.pm.count() != 2 || e.pm.last()["Subject"] != "Unread messages in team" {
		t.Fatalf("mode all: mails=%d %v", e.pm.count(), e.pm.last())
	}
	e.alice.do("POST", "/api/v1/users/me/notifications", map[string]any{"mode": "never"}, 204)
	e.sql(`UPDATE email_digests SET sent_at = now() - interval '3 hours' WHERE kind = 'digest'`)
	e.sql(`UPDATE messages SET created_at = created_at - interval '4 hours'`)
	post()
	e.post("dm too", "10 minutes")
	e.tick()
	if e.pm.count() != 2 {
		t.Fatalf("mode never still mailed: %d", e.pm.count())
	}
}

func TestEmailDigestVerificationAndAdminAlerts(t *testing.T) {
	setup := func(t *testing.T) (*digestEnv, string) {
		e := newDigestEnv(t)
		e.backdateConfirm()
		e.post("hi", "10 minutes")
		e.tick()
		if e.pm.count() != 2 {
			t.Fatalf("digest not sent: %d", e.pm.count())
		}
		return e, "mid-2"
	}
	aged := func(e *digestEnv, d string) { // let Postmark's details "settle" past the wait
		e.sql(`UPDATE email_digests SET sent_at = now() - $1::interval WHERE kind = 'digest'`, d)
		e.sql(`UPDATE messages SET created_at = now() - $1::interval - interval '1 minute' WHERE room_id = $2`, d, e.dm) // still before the digest
	}

	t.Run("delivered, including a delay that resolved", func(t *testing.T) {
		e, id := setup(t)
		e.tick() // too fresh to check
		if e.digestStatus() != "pending" {
			t.Fatalf("checked too early: %s", e.digestStatus())
		}
		e.pm.setEvents(id, `[{"Type":"Transient","Details":{"DeliveryMessage":"try later"}},{"Type":"Delivered","Details":{}}]`)
		aged(e, "3 minutes")
		e.tick()
		if e.digestStatus() != "delivered" || len(e.alerts()) != 0 {
			t.Fatalf("status=%s alerts=%v", e.digestStatus(), e.alerts())
		}
	})

	t.Run("bounce turns the setting off and tells the admin", func(t *testing.T) {
		e, id := setup(t)
		e.pm.setEvents(id, `[{"Type":"Bounced","Details":{"Summary":"smtp;550 5.1.1 no such mailbox"}}]`)
		aged(e, "3 minutes")
		e.tick()
		v := e.alice.do("GET", "/api/v1/users/me/email-digest", nil, 200)
		if e.digestStatus() != "bounced" || v["confirmed"] != false || v["disabled_reason"] != "bounced" {
			t.Fatalf("status=%s view=%v", e.digestStatus(), v)
		}
		a := e.alerts()
		if len(a) != 1 || !strings.Contains(a[0], "dgalice (dgalice@test.invalid)") || !strings.Contains(a[0], "550 5.1.1") || !strings.Contains(a[0], "turned off") {
			t.Fatalf("alerts: %q", a)
		}
		e.tick() // nothing more to say, nothing more mailed
		if len(e.alerts()) != 1 || e.pm.count() != 2 {
			t.Fatalf("repeat: alerts=%d mails=%d", len(e.alerts()), e.pm.count())
		}
		// the admin got it as a DM, visible in the room list
		var dm bool
		for _, r := range e.admin.doArr("GET", "/api/v1/rooms", nil, 200) {
			dm = dm || r.(map[string]any)["type"] == "direct"
		}
		if !dm {
			t.Fatal("admin has no DM room")
		}
	})

	t.Run("spam complaint after delivery", func(t *testing.T) {
		e, id := setup(t)
		e.pm.setEvents(id, `[{"Type":"Delivered","Details":{}}]`)
		aged(e, "3 minutes")
		e.tick()
		if e.digestStatus() != "delivered" {
			t.Fatalf("status %s", e.digestStatus())
		}
		e.pm.setEvents(id, `[{"Type":"Delivered","Details":{}},{"Type":"SubscriptionChanged","Details":{"Origin":"Recipient","SuppressSending":"True"}}]`)
		e.sql(`UPDATE email_digests SET checked_at = now() - interval '1 hour' WHERE kind = 'digest'`)
		e.tick()
		v := e.alice.do("GET", "/api/v1/users/me/email-digest", nil, 200)
		if e.digestStatus() != "bounced" || v["disabled_reason"] != "suppressed" || len(e.alerts()) != 1 {
			t.Fatalf("status=%s view=%v alerts=%q", e.digestStatus(), v, e.alerts())
		}
	})

	t.Run("spam complaint days after delivery", func(t *testing.T) {
		e, id := setup(t)
		e.pm.setEvents(id, `[{"Type":"Delivered","Details":{}}]`)
		aged(e, "3 minutes")
		e.tick()
		e.pm.setEvents(id, `[{"Type":"Delivered","Details":{}},{"Type":"SubscriptionChanged","Details":{"Origin":"Recipient","SuppressSending":"True"}}]`)
		// 3 days old: not re-polled within 6 h, polled after
		e.sql(`UPDATE email_digests SET sent_at = now() - interval '3 days', checked_at = now() - interval '1 hour' WHERE kind = 'digest'`)
		e.tick()
		if e.digestStatus() != "delivered" {
			t.Fatalf("polled too soon: %s", e.digestStatus())
		}
		e.sql(`UPDATE email_digests SET checked_at = now() - interval '7 hours' WHERE kind = 'digest'`)
		e.tick()
		if e.digestStatus() != "bounced" || len(e.alerts()) != 1 {
			t.Fatalf("status=%s alerts=%q", e.digestStatus(), e.alerts())
		}
	})

	t.Run("no verdict after an hour", func(t *testing.T) {
		e, _ := setup(t)
		aged(e, "90 minutes")
		e.tick()
		a := e.alerts()
		if e.digestStatus() != "unknown" || len(a) != 1 || !strings.Contains(a[0], "no delivery confirmation") {
			t.Fatalf("status=%s alerts=%q", e.digestStatus(), a)
		}
		// unknown does not switch the user off
		if v := e.alice.do("GET", "/api/v1/users/me/email-digest", nil, 200); v["confirmed"] != true {
			t.Fatalf("view %v", v)
		}
	})

	t.Run("interrupted send is failed and reported", func(t *testing.T) {
		e := newDigestEnv(t)
		e.sql(`INSERT INTO email_digests (id, user_id, room_id, kind, status, sent_at)
			VALUES (gen_random_uuid(), $1, $2, 'digest', 'sending', now() - interval '20 minutes')`, e.aliceID, e.dm)
		e.tick()
		if a := e.alerts(); len(a) != 1 || !strings.Contains(a[0], "send did not complete") {
			t.Fatalf("alerts %q", a)
		}
	})

	t.Run("provider outage on the status check changes nothing", func(t *testing.T) {
		e, _ := setup(t)
		aged(e, "3 minutes")
		e.pm.setEvents("mid-2", `not json`) // handler wraps this into invalid JSON
		e.tick()
		if e.digestStatus() != "pending" || len(e.alerts()) != 0 {
			t.Fatalf("status=%s alerts=%q", e.digestStatus(), e.alerts())
		}
	})
}

func TestEmailDigestSendErrorsAlertAdmins(t *testing.T) {
	e := newDigestEnv(t)
	const path = "/api/v1/users/me/email-digest"

	// config-class failure: user sees a generic error, admins one alert per hour per cause
	// (3 confirmation mails per user per hour, failed ones included: spread the attempts)
	e.pm.fail = &[3]any{422, 1235, "The stream provided does not exist on this server."}
	e.admin.do("PUT", path, map[string]any{"delay_minutes": 5}, 400)
	e.pm.fail = &[3]any{422, 1235, "The stream provided does not exist on this server."}
	e.bob.do("PUT", path, map[string]any{"delay_minutes": 5}, 400)
	a := e.alerts()
	if len(a) != 1 || !strings.Contains(a[0], "postmark:1235") || !strings.Contains(a[0], "Mail settings") {
		t.Fatalf("config alerts: %q", a)
	}
	var audits int
	if err := e.svc.Store.Q.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'mail.problem'`).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("audit rows %d err %v (every event is audited, even throttled)", audits, err)
	}

	// a different cause alerts separately
	e.pm.fail = &[3]any{422, 413, "This account is not approved to send email."}
	e.admin.do("PUT", path, map[string]any{"delay_minutes": 5}, 400)
	if len(e.alerts()) != 2 {
		t.Fatalf("alerts %q", e.alerts())
	}

	// rejected recipient: alert per event, setting off with a reason
	e.pm.fail = &[3]any{422, 406, "inactive recipient"}
	e.bob.do("PUT", path, map[string]any{"delay_minutes": 5}, 400)
	a = e.alerts()
	if len(a) != 3 || !strings.Contains(a[2], "dgbob (dgbob@test.invalid)") || !strings.Contains(a[2], "inactive recipient") {
		t.Fatalf("recipient alert: %q", a)
	}
	if v := e.bob.do("GET", path, nil, 200); v["disabled_reason"] != "rejected" {
		t.Fatalf("view %v", v)
	}
	if strings.Contains(strings.Join(a, "\n"), "tok") && strings.Contains(strings.Join(a, "\n"), "server_token") {
		t.Fatal("alert leaks provider credentials")
	}
}
