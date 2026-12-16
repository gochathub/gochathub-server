package mail

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/gochathub/gochathub-server/internal/service"
)

func TestPostmarkSendTracked(t *testing.T) {
	ctx := context.Background()
	srv, s := fake(t, 200, `{"ErrorCode":0,"Message":"OK","MessageID":"mid-1"}`)
	pm := &Postmark{Token: "tok", From: "c@x.test", Stream: "outbound", BaseURL: srv.URL}
	id, err := pm.SendTracked(ctx, service.Mail{To: "a@x.test", Subject: "s", Body: "b",
		Stream: "chat-digests", Tag: "digest", Metadata: map[string]string{"digest_id": "d1"}})
	if err != nil || id != "mid-1" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(s.body), &body); err != nil {
		t.Fatal(err)
	}
	if body["MessageStream"] != "chat-digests" || body["Tag"] != "digest" ||
		body["TrackOpens"] != false || body["TrackLinks"] != "None" ||
		body["Metadata"].(map[string]any)["digest_id"] != "d1" {
		t.Fatalf("body: %s", s.body)
	}
}

func TestPostmarkSendRejected(t *testing.T) {
	srv, _ := fake(t, 422, `{"ErrorCode":406,"Message":"inactive recipient"}`)
	_, err := (&Postmark{Token: "t", From: "c@x.test", BaseURL: srv.URL}).SendTracked(context.Background(), msg)
	var me *service.MailError
	if !errors.As(err, &me) || me.Code != 406 || me.HTTP != 422 {
		t.Fatalf("err=%v", err)
	}
	// a 200 carrying a non-zero ErrorCode is still a failure
	srv2, _ := fake(t, 200, `{"ErrorCode":300,"Message":"bad address"}`)
	_, err = (&Postmark{Token: "t", From: "c@x.test", BaseURL: srv2.URL}).SendTracked(context.Background(), msg)
	if !errors.As(err, &me) || me.Code != 300 {
		t.Fatalf("err=%v", err)
	}
}

func TestPostmarkStatus(t *testing.T) {
	cases := []struct {
		name, reply string
		want        service.MailStatus
	}{
		{"none", `{"MessageEvents":[]}`, service.MailStatus{}},
		{"delivered", `{"MessageEvents":[{"Type":"Delivered","Details":{}}]}`, service.MailStatus{Delivered: true}},
		{"bounced", `{"MessageEvents":[{"Type":"Bounced","Details":{"Summary":"smtp;550 no such user"}}]}`,
			service.MailStatus{Bounced: true, Detail: "smtp;550 no such user"}},
		{"suppressed", `{"MessageEvents":[{"Type":"SubscriptionChanged","Details":{"Origin":"Recipient","SuppressSending":"True"}}]}`,
			service.MailStatus{Suppressed: true, Detail: "address suppressed by Postmark (origin: Recipient)"}},
		{"not suppressed", `{"MessageEvents":[{"Type":"SubscriptionChanged","Details":{"SuppressSending":"False"}}]}`, service.MailStatus{}},
		{"transient then delivered", `{"MessageEvents":[{"Type":"Transient","Details":{"DeliveryMessage":"try later"}},{"Type":"Delivered","Details":{}}]}`,
			service.MailStatus{Transient: true, Delivered: true, Detail: "try later"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, s := fake(t, 200, c.reply)
			got, err := (&Postmark{Token: "tok", BaseURL: srv.URL}).Status(context.Background(), "mid 1")
			if err != nil || got != c.want {
				t.Fatalf("got %+v err=%v want %+v", got, err, c.want)
			}
			if s.method != "GET" || s.path != "/messages/outbound/mid 1/details" || s.h.Get("X-Postmark-Server-Token") != "tok" {
				t.Fatalf("%+v", s)
			}
		})
	}
	srv, _ := fake(t, 404, `{"ErrorCode":701,"Message":"not found"}`)
	if _, err := (&Postmark{Token: "t", BaseURL: srv.URL}).Status(context.Background(), "x"); err == nil {
		t.Fatal("404 must be an error, not an empty status")
	}
}
