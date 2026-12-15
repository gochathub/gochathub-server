package httpapi_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gochathub/gochathub-server/internal/push"
	"github.com/gochathub/gochathub-server/internal/testutil"
)

// TestPushDelivery drives the real send path end to end: message → mode policy
// → encrypted web push to a registered endpoint. The receiver is a local HTTP
// server standing in for the push service (ntfy); payloads are decrypted with
// the device's key to prove they carry identifiers only.
func TestPushDelivery(t *testing.T) {
	url := testURL(t)
	ts, svc := newServer(t, url, nil)
	sender := svc.Sender.(*push.Sender)
	sender.AllowHosts = []string{"127.0.0.1"} // the SSRF guard otherwise rejects the loopback receiver
	seedUsers(t, svc, "pdalice", "pdbob")
	base := &client{t: t, b: ts.URL}
	alice := base.forUser(svc, "pdalice")
	bob := base.forUser(svc, "pdbob")
	bobID := bob.str(bob.do("GET", "/api/v1/users/me", nil, 200), "id")

	priv, p256dh, auth, err := testutil.ReceiverKey()
	if err != nil {
		t.Fatal(err)
	}
	hits := make(chan []byte, 8)
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hits <- b
		w.WriteHeader(201)
	}))
	t.Cleanup(recv.Close)

	reg := bob.do("POST", "/api/v1/devices", map[string]any{
		"platform": "android", "client_name": "c",
		"push_registration": map[string]any{
			"endpoint":    recv.URL + "/up/bob",
			"public_key":  base64.RawURLEncoding.EncodeToString(p256dh),
			"auth_secret": base64.RawURLEncoding.EncodeToString(auth),
		},
	}, 201)
	// the validation ping is not a chat push; then mark the endpoint validated
	select {
	case <-hits:
	case <-time.After(3 * time.Second):
		t.Fatal("no validation ping reached the endpoint")
	}
	ep, err := svc.Store.PushEndpointForDeviceByDevice(context.Background(), bob.str(reg, "device_id"), bobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Store.ValidatePushEndpoint(context.Background(), ep.ID); err != nil {
		t.Fatal(err)
	}

	expectPush := func(label string, want bool) []byte {
		t.Helper()
		select {
		case b := <-hits:
			if !want {
				t.Fatalf("%s: unexpected push", label)
			}
			return b
		case <-time.After(1500 * time.Millisecond):
			if want {
				t.Fatalf("%s: expected a push, none arrived", label)
			}
			return nil
		}
	}
	send := func(c *client, room, body string) map[string]any {
		return c.do("POST", "/api/v1/rooms/"+room+"/messages", map[string]any{"body": body}, 201)
	}

	dm := alice.str(alice.do("POST", "/api/v1/rooms", map[string]any{"type": "direct", "members": []string{bobID}}, 201), "id")
	group := alice.str(alice.do("POST", "/api/v1/rooms", map[string]any{
		"type": "group_direct", "name": "team", "members": []string{bobID}}, 201), "id")

	// default mode: a plain DM pushes, with identifiers only
	m := send(alice, dm, "hello bob")
	wire := expectPush("default DM", true)
	plain, err := testutil.DecryptRFC8291(wire, priv, p256dh, auth)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(plain, &got); err != nil {
		t.Fatalf("payload %q: %v", plain, err)
	}
	if got["type"] != "chat.message" || got["room_id"] != dm || got["message_id"] != alice.str(m, "id") || len(got) != 3 {
		t.Fatalf("payload = %v, want identifiers only", got)
	}

	// default mode: a channel message without a mention stays quiet; a mention pushes
	send(alice, group, "no mention here")
	expectPush("group, no mention", false)
	send(alice, group, "hey @pdbob")
	expectPush("group, mention", true)

	// "directs": DM yes, mention in a channel no
	bob.do("POST", "/api/v1/users/me/notifications", map[string]any{"mode": "directs"}, 204)
	send(alice, group, "again @pdbob")
	expectPush("directs, group mention", false)
	send(alice, dm, "dm again")
	expectPush("directs, DM", true)

	// "all": every message; per-room "never" override wins for that room
	bob.do("POST", "/api/v1/users/me/notifications", map[string]any{"mode": "all"}, 204)
	send(alice, group, "plain group message")
	expectPush("all, group", true)
	bob.do("POST", "/api/v1/users/me/notifications", map[string]any{"room_id": dm, "mode": "never"}, 204)
	send(alice, dm, "muted dm")
	expectPush("never override, DM", false)

	// viewing the room (WS subscription) suppresses the push
	bob.do("POST", "/api/v1/users/me/notifications", map[string]any{"room_id": dm, "mode": "all"}, 204)
	sender.ActiveIn = func(userID, roomID string) bool { return userID == bobID && roomID == dm }
	send(alice, dm, "bob is looking at this room")
	expectPush("subscribed room", false)
	send(alice, group, "other room still pushes")
	expectPush("other room while subscribed elsewhere", true)

	// the author never gets a push for their own message
	sender.ActiveIn = nil
	send(bob, dm, "bob writes")
	expectPush("author's own message", false)
}
