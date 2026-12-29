package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gochathub/gochathub-server/internal/id"
	"github.com/gochathub/gochathub-server/internal/push"
	"github.com/gochathub/gochathub-server/internal/store"
)

// Run ticks until ctx ends. ponytail: single instance; a second server process
// would double-send, an advisory lock around Tick is the upgrade.
func (d *DigestService) Run(ctx context.Context) {
	iv := d.Interval
	if iv <= 0 {
		iv = time.Minute
	}
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.Tick(ctx)
		}
	}
}

// Tick runs one send pass and one verification pass. No-op unless Postmark is active.
func (d *DigestService) Tick(ctx context.Context) {
	t, ok := d.tracked(ctx)
	if !ok {
		return
	}
	d.sendPass(ctx)
	d.verify(ctx, t)
}

func (d *DigestService) sendPass(ctx context.Context) {
	msgs, err := d.App.Store.DigestMessages(ctx, digestCooldown)
	if err != nil {
		d.App.Log.WarnContext(ctx, "email digest: candidate query failed", "err", err)
		return
	}
	for i := 0; i < len(msgs); {
		j := i
		for j < len(msgs) && msgs[j].UserID == msgs[i].UserID && msgs[j].RoomID == msgs[i].RoomID {
			j++
		}
		d.sendDigest(ctx, msgs[i:j])
		i = j
	}
}

// sendDigest applies the per-message push policy and the presence check, then
// mails one digest for the (user, room) group. No message text leaves the server.
func (d *DigestService) sendDigest(ctx context.Context, g []store.DigestMsg) {
	first := g[0]
	skip := func(reason string) {
		for _, m := range g {
			d.auditSkip(ctx, m.UserID, m.MessageID, reason)
		}
	}
	if d.App.Notify != nil && d.App.Notify.Connected(first.UserID) {
		skip("connected")
		return
	}
	if first.LastSeenAt != nil && time.Since(*first.LastSeenAt) < digestSeenWindow {
		skip("seen_recently")
		return
	}
	mode, err := d.App.Store.MemberNotifModeWithDefault(ctx, first.UserID, first.RoomID)
	if err != nil {
		mode = "mentions" // no default row is written at user creation
	}
	var names []string
	n := 0
	var messageIDs []string
	for _, m := range g {
		if !push.WantsPush(mode, first.RoomType == "direct", m.Mentioned) {
			d.auditSkip(ctx, m.UserID, m.MessageID, "preference_"+mode)
			continue
		}
		messageIDs = append(messageIDs, m.MessageID)
		n++
		if name := oneLine(m.AuthorName); !contains(names, name) {
			names = append(names, name)
		}
	}
	if n == 0 {
		return
	}
	u, err := d.App.Store.UserByID(ctx, first.UserID)
	if err != nil {
		d.App.Log.WarnContext(ctx, "email digest: user lookup failed", "user", first.UserID, "err", err)
		return
	}
	link := strings.TrimRight(d.App.BaseOrigin, "/") + "/chat/" + first.RoomID + "/"
	var subject, what string
	if first.RoomType == "direct" {
		subject, what = "Unread message from "+names[0], names[0]
	} else {
		room := oneLine(first.RoomName)
		if room == "" {
			room = "a group chat"
		}
		subject, what = "Unread messages in "+room, strings.Join(names, ", ")+" in "+room
	}
	rid := first.RoomID
	err = d.sendMail(ctx, u, &rid, "digest", n, Mail{
		To:      first.Email,
		Subject: subject,
		Body: fmt.Sprintf("You have %d unread message(s) from %s.\n\nOpen: %s\n\nYou get this email because you turned on email notifications. Turn them off in your goChatHub settings.\n",
			n, what, link),
	}, messageIDs...)
	if err != nil {
		d.App.Log.WarnContext(ctx, "email digest: send failed", "user", first.UserID, "err", err)
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// verify settles sent mails against the provider's message events.
// ponytail: rows are polled until a verdict or 24 h (delivered ones, to catch a
// later spam complaint); a push-style webhook would replace the polling.
func (d *DigestService) verify(ctx context.Context, t TrackedMailer) {
	stale, err := d.App.Store.FailStaleDigests(ctx, digestStaleSending)
	if err != nil {
		d.App.Log.WarnContext(ctx, "email digest: stale sweep failed", "err", err)
	}
	for _, r := range stale {
		d.problemFor(ctx, r, "send did not complete", "", "the mail was not sent (server stopped mid-send).")
	}
	rows, err := d.App.Store.PendingDigests(ctx, digestSettle, digestPollBatch)
	if err != nil {
		d.App.Log.WarnContext(ctx, "email digest: pending query failed", "err", err)
		return
	}
	for _, r := range rows {
		if r.ProviderID == nil {
			continue
		}
		st, err := t.Status(ctx, *r.ProviderID)
		if err != nil {
			d.App.Log.WarnContext(ctx, "email digest: status check failed", "digest", r.ID, "err", err)
			continue // transient API trouble never changes a verdict
		}
		switch {
		case st.Bounced || st.Suppressed:
			reason := "bounced"
			if !st.Bounced {
				reason = "suppressed"
			}
			_ = d.App.Store.SetDigestResult(ctx, r.ID, "bounced", st.Detail)
			_ = d.App.Store.DisableDigest(ctx, r.UserID, reason)
			d.problemFor(ctx, r, "bounced or flagged by the recipient's provider", st.Detail, "email notifications turned off for this user.")
		case st.Delivered && r.Status == "delivered":
			_ = d.App.Store.TouchDigest(ctx, r.ID)
		case st.Delivered:
			_ = d.App.Store.SetDigestResult(ctx, r.ID, "delivered", "")
		case r.Status == "pending" && time.Since(r.SentAt) > digestUnknownAfter:
			_ = d.App.Store.SetDigestResult(ctx, r.ID, "unknown", st.Detail)
			d.problemFor(ctx, r, "no delivery confirmation after 1 hour", st.Detail, "no change; the mail may still arrive.")
		}
	}
}

// problemFor builds an alert for a stored mail.
func (d *DigestService) problemFor(ctx context.Context, r store.DigestRow, title, detail, action string) {
	u, err := d.App.Store.UserByID(ctx, r.UserID)
	if err != nil {
		return
	}
	d.alert(ctx, mailProblem{Title: title, User: &u, RoomID: r.RoomID, Detail: detail, Action: action})
}

// mailProblem is one thing wrong with outbound mail. Cause != "" marks a
// config-class problem, alerted at most once an hour per cause.
type mailProblem struct {
	Title, Cause, Detail, Action string
	User                         *store.UserRow
	RoomID                       *string
}

// alert records the problem in the audit log and DMs every enabled admin from
// the mail-alert bot. Failures here are logged, never returned: reporting must
// not stop the worker.
func (d *DigestService) alert(ctx context.Context, p mailProblem) {
	st := d.App.Store
	detail, _ := json.Marshal(map[string]any{"title": p.Title, "cause": p.Cause, "detail": truncateStr(p.Detail, 300), "user_id": p.User.ID})
	if err := st.Audit(ctx, "", "mail.problem", "user", p.User.ID, detail, nil); err != nil {
		d.App.Log.WarnContext(ctx, "mail alert: audit failed", "err", err)
	}
	var body string
	if p.Cause != "" {
		due, count, err := st.AlertDue(ctx, p.Cause, time.Hour)
		if err != nil {
			d.App.Log.WarnContext(ctx, "mail alert: throttle failed", "err", err)
			return
		}
		if !due {
			return
		}
		body = fmt.Sprintf("Email problem: %s\nCause: %s (%d failure(s) since the last alert)\nDetail: %s\nAction: %s",
			p.Title, p.Cause, count, truncateStr(p.Detail, 300), p.Action)
	} else {
		email := ""
		if p.User.Email != nil {
			email = *p.User.Email
		}
		body = fmt.Sprintf("Email problem: %s\nUser: %s (%s)\n", p.Title, oneLine(p.User.Username), oneLine(email))
		if p.RoomID != nil {
			if r, err := st.RoomByID(ctx, *p.RoomID); err == nil && r.Name != nil && *r.Name != "" {
				body += "Room: " + oneLine(*r.Name) + "\n"
			}
		}
		if p.Detail != "" {
			body += "Detail: " + truncateStr(p.Detail, 300) + "\n"
		}
		body += "Action: " + p.Action
	}
	d.dmAdmins(ctx, body)
}

func (d *DigestService) dmAdmins(ctx context.Context, body string) {
	st := d.App.Store
	users, err := st.ListUsers(ctx)
	if err != nil {
		d.App.Log.WarnContext(ctx, "mail alert: admin lookup failed", "err", err)
		return
	}
	var bot *store.UserRow
	posted := 0
	for _, a := range users {
		if a.Role != "admin" || !a.Enabled {
			continue
		}
		if bot == nil {
			b, err := d.alertBot(ctx)
			if err != nil {
				d.App.Log.WarnContext(ctx, "mail alert: bot setup failed", "err", err)
				return
			}
			bot = &b
		}
		roomID, err := d.alertRoom(ctx, *bot, a.ID)
		if err != nil {
			d.App.Log.WarnContext(ctx, "mail alert: dm setup failed", "admin", a.ID, "err", err)
			continue
		}
		p := Principal{UserID: bot.ID, Username: bot.Username, Role: bot.Role, Kind: "system"}
		if _, err := d.App.Messages.Create(ctx, p, roomID, MessageInput{Body: body, SkipMentions: true}); err != nil {
			d.App.Log.WarnContext(ctx, "mail alert: post failed", "admin", a.ID, "err", err)
			continue
		}
		posted++
	}
	if posted == 0 {
		d.App.Log.WarnContext(ctx, "mail alert: no admin was notified (audit log has the event)")
	}
}

// alertBot returns the system account that posts alerts, creating it on first
// use (same shape as webhook bots: role bot, unusable password hash).
func (d *DigestService) alertBot(ctx context.Context) (store.UserRow, error) {
	b, err := d.App.Store.UserByUsername(ctx, alertBotUsername)
	if err == nil {
		return b, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.UserRow{}, err
	}
	b = store.UserRow{ID: id.NewID(), Username: alertBotUsername, DisplayName: "Mail alerts",
		PasswordHash: "!", Role: "bot", Enabled: true, Preferences: []byte(`{}`)}
	return b, d.App.Store.InsertUser(ctx, &b)
}

// alertRoom returns the bot<->admin DM, creating it on first use. The DM
// privacy preference is not consulted: this is an operator message.
func (d *DigestService) alertRoom(ctx context.Context, bot store.UserRow, adminID string) (string, error) {
	st := d.App.Store
	rid, err := st.GetDirectRoomBetween(ctx, bot.ID, adminID)
	if err == nil {
		return rid, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	room := &store.RoomRow{ID: id.NewID(), Type: "direct", CreatedBy: bot.ID}
	err = st.WithTx(ctx, func(tx *store.Store) error {
		if err := tx.CreateRoom(ctx, room, true); err != nil {
			return err
		}
		return tx.AddMember(ctx, room.ID, adminID, "member")
	})
	return room.ID, err
}
