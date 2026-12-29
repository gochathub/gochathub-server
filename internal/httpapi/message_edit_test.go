package httpapi_test

import "testing"

func TestEditIsAuthorOnlyAndBridgedRoomsRefuseChanges(t *testing.T) {
	e := newDigestEnv(t) // server with alice, bob (author) and their DM
	room := e.bob.str(e.bob.do("POST", "/api/v1/rooms", map[string]any{
		"type": "group_direct", "name": "g", "members": []string{e.aliceID}}, 201), "id")
	id := e.bob.str(e.bob.do("POST", "/api/v1/rooms/"+room+"/messages", map[string]any{"body": "mine"}, 201), "id")

	// neither a server admin nor a member may rewrite someone else's words
	e.sql(`UPDATE users SET role = 'admin' WHERE id = $1`, e.aliceID)
	e.alice.do("PATCH", "/api/v1/messages/"+id, map[string]any{"body": "forged"}, 403)
	e.bob.do("PATCH", "/api/v1/messages/"+id, map[string]any{"body": "fixed"}, 200)

	// bridged rooms: a local-only change would diverge from the remote server
	e.sql(`UPDATE rooms SET source = 'rocket_chat' WHERE id = $1`, room)
	e.bob.do("PATCH", "/api/v1/messages/"+id, map[string]any{"body": "again"}, 400)
	e.bob.do("DELETE", "/api/v1/messages/"+id, nil, 400)
}
