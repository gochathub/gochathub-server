package service

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gochathub/gochathub-server/internal/id"
	"github.com/gochathub/gochathub-server/internal/store"
)

// tokenKey is the stored form of a confirmation token (hex of its hash).
func tokenKey(token string) string { return hex.EncodeToString(id.HashToken(token)) }

// Email digests for unread messages (docs/EMAIL_DIGEST_DESIGN.md): opt-in with
// emailed confirmation, one digest per user+room, delivery verified through
// Postmark, every failure reported to the admins by chat DM.
const (
	// DigestStream is the Postmark message stream digests go through.
	DigestStream = "chat-digests"

	digestCooldown       = time.Hour
	digestSeenWindow     = 5 * time.Minute  // seen this recently: not mailed
	digestSettle         = 2 * time.Minute  // Postmark's details lag the send
	digestUnknownAfter   = time.Hour        // no verdict by then: status 'unknown'
	digestStaleSending   = 10 * time.Minute // insert-then-crash leaves 'sending'
	digestConfirmTTL     = 24 * time.Hour
	digestConfirmPerHour = 3
	digestPollBatch      = 50
	alertBotUsername     = "bot-mail-alerts"
)

var (
	// ErrUnavailable: the feature needs Postmark as the active mail provider and ORIGIN set.
	ErrUnavailable = errors.New("unavailable")
	// ErrTooMany: rate limited.
	ErrTooMany = errors.New("too many requests")

	digestDelays = []int{5, 15, 30, 60}
)

// DigestService owns the settings API, the unread-mail worker and the admin alerts.
type DigestService struct {
	App      *App
	Interval time.Duration // worker tick; 0 = 1 minute
}

// DigestView is the caller's email-notification setting.
type DigestView struct {
	DelayMinutes   *int   `json:"delay_minutes"` // nil = off
	Email          string `json:"email,omitempty"`
	Confirmed      bool   `json:"confirmed"`
	DisabledReason string `json:"disabled_reason,omitempty"`
	Available      bool   `json:"available"`
}

// available: Postmark is the active provider and links have a base.
func (d *DigestService) tracked(ctx context.Context) (TrackedMailer, bool) {
	if d.App.BaseOrigin == "" {
		return nil, false
	}
	t, err := d.App.MailCfg.Tracked(ctx)
	return t, err == nil
}

func (d *DigestService) Get(ctx context.Context, p Principal) (DigestView, error) {
	u, err := d.App.Store.UserByID(ctx, p.UserID)
	if err != nil {
		return DigestView{}, err
	}
	_, ok := d.tracked(ctx)
	v := DigestView{Available: ok}
	if u.Email != nil {
		v.Email = *u.Email
	}
	s, err := d.App.Store.DigestSettingsByUser(ctx, p.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return DigestView{}, err
	}
	v.DelayMinutes = &s.DelayMinutes
	v.Confirmed = s.ConfirmedAt != nil && s.Email == v.Email
	if s.DisabledReason != nil {
		v.DisabledReason = *s.DisabledReason
	}
	return v, nil
}

// Set changes the delay (nil = off). A new or changed address, or a setting
// disabled by a bounce, starts over with a confirmation email.
func (d *DigestService) Set(ctx context.Context, p Principal, delay *int) (DigestView, error) {
	st := d.App.Store
	if delay == nil {
		if err := st.DeleteDigestSettings(ctx, p.UserID); err != nil {
			return DigestView{}, err
		}
		return d.Get(ctx, p)
	}
	if !slices.Contains(digestDelays, *delay) {
		return DigestView{}, bad("delay_minutes must be one of 5, 15, 30, 60 (or null to turn off)")
	}
	u, err := st.UserByID(ctx, p.UserID)
	if err != nil {
		return DigestView{}, err
	}
	if u.Email == nil || *u.Email == "" {
		return DigestView{}, bad("add an email address to your account first")
	}
	if _, ok := d.tracked(ctx); !ok {
		return DigestView{}, ErrUnavailable
	}
	cur, err := st.DigestSettingsByUser(ctx, p.UserID)
	if err == nil && cur.Email == *u.Email && cur.ConfirmedAt != nil && cur.DisabledReason == nil {
		if err := st.SetDigestDelay(ctx, p.UserID, *delay); err != nil {
			return DigestView{}, err
		}
		return d.Get(ctx, p)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return DigestView{}, err
	}
	n, err := st.CountDigests(ctx, p.UserID, "confirm", time.Now().Add(-time.Hour))
	if err != nil {
		return DigestView{}, err
	}
	if n >= digestConfirmPerHour {
		return DigestView{}, ErrTooMany
	}
	token := id.NewToken()
	if err := st.ResetDigestSettings(ctx, p.UserID, *delay, *u.Email, tokenKey(token), time.Now().Add(digestConfirmTTL)); err != nil {
		return DigestView{}, err
	}
	if err := st.Audit(ctx, p.UserID, "email_digest.enable", "user", p.UserID, []byte(`{}`), nil); err != nil {
		return DigestView{}, err
	}
	if err := d.sendMail(ctx, u, nil, "confirm", 0, Mail{
		To:      *u.Email,
		Subject: "Confirm email notifications",
		Body: fmt.Sprintf("Confirm that you want goChatHub to email you about unread messages:\n%s/confirm-email#token=%s\n\nThe link is valid for 24 hours. If you didn't ask for this, ignore this email.\n",
			strings.TrimRight(d.App.BaseOrigin, "/"), token),
	}); err != nil {
		return DigestView{}, bad("the confirmation email could not be sent; an admin has been notified")
	}
	return d.Get(ctx, p)
}

// Confirm consumes the emailed token. Unknown, used and expired tokens are ErrNotFound.
func (d *DigestService) Confirm(ctx context.Context, token string) error {
	uid, err := d.App.Store.ConfirmDigest(ctx, tokenKey(token))
	if err != nil {
		return err
	}
	return d.App.Store.Audit(ctx, uid, "email_digest.confirm", "user", uid, []byte(`{}`), nil)
}

// sendMail records the mail first (at-most-once), sends it through the
// tracked provider and, on failure, reports it. Nil error = accepted by the
// provider; delivery is verified later by verify().
func (d *DigestService) sendMail(ctx context.Context, u store.UserRow, roomID *string, kind string, unread int, m Mail, messageIDs ...string) error {
	t, ok := d.tracked(ctx)
	if !ok {
		return ErrUnavailable
	}
	row := store.DigestRow{ID: id.NewID(), UserID: u.ID, RoomID: roomID, Kind: kind, UnreadCount: unread}
	if err := d.App.Store.InsertDigest(ctx, row); err != nil {
		return err
	}
	m.Stream, m.Tag, m.Metadata = DigestStream, kind, map[string]string{"digest_id": row.ID}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pid, err := t.SendTracked(sctx, m)
	detail := map[string]any{"kind": kind, "digest_id": row.ID, "to": m.To}
	if roomID != nil {
		detail["room_id"], detail["message_ids"] = *roomID, messageIDs
	}
	if err != nil {
		detail["error"] = errText(err)
		d.App.audit(ctx, "", "notification.email_failed", "user", u.ID, detail)
	} else {
		d.App.audit(ctx, "", "notification.email_sent", "user", u.ID, detail)
	}
	if err != nil {
		_ = d.App.Store.SetDigestResult(ctx, row.ID, "failed", errText(err))
		d.sendFailed(ctx, u, roomID, err)
		return err
	}
	return d.App.Store.SetDigestSent(ctx, row.ID, pid)
}

func errText(err error) string {
	var me *MailError
	if errors.As(err, &me) {
		return fmt.Sprintf("code %d: %s", me.Code, me.Message)
	}
	return truncateStr(err.Error(), 300)
}

func truncateStr(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// sendFailed classifies a send-time error. A rejected recipient (inactive 406,
// invalid 300) turns the setting off; everything else is a config/transport
// problem, throttled per cause.
func (d *DigestService) sendFailed(ctx context.Context, u store.UserRow, roomID *string, err error) {
	var me *MailError
	if errors.As(err, &me) && (me.Code == 406 || me.Code == 300) {
		_ = d.App.Store.DisableDigest(ctx, u.ID, "rejected")
		d.alert(ctx, mailProblem{Title: "recipient rejected by provider", User: &u, RoomID: roomID,
			Detail: errText(err), Action: "email notifications turned off for this user."})
		return
	}
	cause := "send:transport"
	if me != nil {
		cause = fmt.Sprintf("postmark:%d", me.Code)
	}
	d.alert(ctx, mailProblem{Title: "provider rejected a send", Cause: cause, User: &u, RoomID: roomID,
		Detail: errText(err), Action: "check Admin → Mail settings (Postmark token, stream and sender)."})
}

// oneLine strips control characters from names that end up in subjects and alerts.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}
