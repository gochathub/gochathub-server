package httpapi_test

import (
	"sync"
	"testing"

	"github.com/gochathub/gochathub-server/internal/model"
	"github.com/gochathub/gochathub-server/internal/service"
)

// userEvents records user-addressed events on top of the real notifier.
type userEvents struct {
	service.Notifier
	mu  sync.Mutex
	got map[string][]string // user id -> event types
}

func (n *userEvents) ToUser(uid string, env model.WSEnvelope) {
	n.mu.Lock()
	n.got[uid] = append(n.got[uid], env.Type)
	n.mu.Unlock()
	n.Notifier.ToUser(uid, env)
}

func (n *userEvents) count(uid, typ string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, t := range n.got[uid] {
		if t == typ {
			c++
		}
	}
	return c
}

// TestReadStateReachesOtherDevices: clients subscribe only to the room they are
// viewing, so a read made on one device must reach the reader's other devices
// by user, not by room subscription — otherwise their unread badge stays up.
func TestReadStateReachesOtherDevices(t *testing.T) {
	url := testURL(t)
	ts, svc := newServer(t, url, nil)
	rec := &userEvents{Notifier: svc.Notify, got: map[string][]string{}}
	svc.Notify = rec
	seedUsers(t, svc, "rsalice", "rsbob")
	base := &client{t: t, b: ts.URL}
	alice := base.forUser(svc, "rsalice")
	bob := base.forUser(svc, "rsbob")
	bobID := bob.str(bob.do("GET", "/api/v1/users/me", nil, 200), "id")

	room := alice.str(alice.do("POST", "/api/v1/rooms", map[string]any{
		"type": "group_direct", "name": "sync", "members": []string{bobID}}, 201), "id")
	msg := alice.str(alice.do("POST", "/api/v1/rooms/"+room+"/messages", map[string]any{"body": "hi"}, 201), "id")

	bob.do("POST", "/api/v1/rooms/"+room+"/read", map[string]any{"message_id": msg}, 204)
	if n := rec.count(bobID, "room.read_state_changed"); n != 1 {
		t.Fatalf("reader got %d room.read_state_changed user events, want 1", n)
	}
}
