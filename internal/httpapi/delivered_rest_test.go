package httpapi_test

import "testing"

// TestDeliveredOverREST: a client that learns of a message outside the
// WebSocket (a push) can still acknowledge delivery, so the sender's checks
// move from "sent" to "delivered" before the recipient opens the room.
func TestDeliveredOverREST(t *testing.T) {
	url := testURL(t)
	ts, svc := newServer(t, url, nil)
	seedUsers(t, svc, "dlalice", "dlbob", "dlcarol")
	base := &client{t: t, b: ts.URL}
	alice := base.forUser(svc, "dlalice")
	bob := base.forUser(svc, "dlbob")
	carol := base.forUser(svc, "dlcarol")
	bobID := bob.str(bob.do("GET", "/api/v1/users/me", nil, 200), "id")

	dm := alice.str(alice.do("POST", "/api/v1/rooms", map[string]any{"type": "direct", "members": []string{bobID}}, 201), "id")
	msg := alice.str(alice.do("POST", "/api/v1/rooms/"+dm+"/messages", map[string]any{"body": "hi"}, 201), "id")

	state := func() map[string]any {
		r, _ := alice.do("GET", "/api/v1/messages/"+msg, nil, 200)["receipts"].(map[string]any)
		return r
	}
	if r := state(); r != nil {
		t.Fatalf("fresh message already has receipts: %v", r)
	}

	carol.do("POST", "/api/v1/messages/"+msg+"/delivered", nil, 403) // not a member
	bob.do("POST", "/api/v1/messages/"+msg+"/delivered", nil, 204)
	bob.do("POST", "/api/v1/messages/"+msg+"/delivered", nil, 204) // idempotent
	r := state()
	if r == nil || r["delivered_at"] == nil || r["read_at"] != nil {
		t.Fatalf("after bob's ack: receipts = %v, want delivered only", r)
	}
	bob.do("POST", "/api/v1/messages/00000000-0000-0000-0000-000000000000/delivered", nil, 404)
}
