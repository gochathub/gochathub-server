package httpapi_test

import (
	"context"
	"strings"
	"testing"
	"time"
)

// auditRows returns the detail JSON of every audit row for (action, target).
func auditRows(e *digestEnv, action, target string) []string {
	e.t.Helper()
	rows, err := e.svc.Store.ListAudit(context.Background(), action, "", target, nil, "", 100)
	if err != nil {
		e.t.Fatal(err)
	}
	out := []string{}
	for _, r := range rows {
		out = append(out, string(r.Detail))
	}
	return out
}

// one waits for exactly one row (notification rows are written in the
// background) and checks that its detail contains every fragment.
func one(e *digestEnv, action, target string, want ...string) {
	e.t.Helper()
	var got []string
	for range 100 {
		if got = auditRows(e, action, target); len(got) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) != 1 {
		e.t.Fatalf("%s %s: want 1 row, got %v", action, target, got)
	}
	flat := strings.ReplaceAll(got[0], " ", "")
	for _, w := range want {
		if !strings.Contains(flat, w) {
			e.t.Fatalf("%s: %s lacks %s", action, got[0], w)
		}
	}
}

func TestMessageAndNotificationAudit(t *testing.T) {
	e := newDigestEnv(t)
	e.backdateConfirm()

	id := e.post("first", "10 minutes")
	one(e, "message.create", id, `"body":"first"`, e.dm)
	one(e, "notification.websocket", id, `"event":"message.created"`)
	one(e, "notification.push", id, e.aliceID)
	one(e, "notification.email", id, e.aliceID, `"outcome":"queued"`)

	// alice seen recently: skip recorded once, not on every tick
	e.seen = true
	e.sql(`UPDATE users SET last_seen_at = now() WHERE id = $1`, e.aliceID)
	e.tick()
	e.tick()
	one(e, "notification.email_skipped", id, `"reason":"seen_recently"`)

	e.seen = false
	e.tick()
	// newest first: the digest, then the opt-in confirmation
	sent := auditRows(e, "notification.email_sent", e.aliceID)
	if len(sent) != 2 || !strings.Contains(sent[0], "digest") || !strings.Contains(sent[0], id) {
		t.Fatalf("email_sent: %v", sent)
	}

	e.bob.do("PATCH", "/api/v1/messages/"+id, map[string]any{"body": "second"}, 200)
	one(e, "message.edit", id, `"old_body":"first"`, `"body":"second"`)
	e.bob.do("DELETE", "/api/v1/messages/"+id, nil, 200)
	one(e, "message.delete", id, `"old_body":"second"`)
}
