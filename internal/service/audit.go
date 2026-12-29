package service

import (
	"context"

	"github.com/gochathub/gochathub-server/internal/model"
	"github.com/gochathub/gochathub-server/internal/push"
)

// Message and notification auditing (ADR-031).

// audit writes a row best effort: a failed audit insert never blocks delivery.
func (a *App) audit(ctx context.Context, actorID, action, targetType, targetID string, detail any) {
	if err := a.Store.AuditJSON(ctx, actorID, action, targetType, targetID, detail); err != nil {
		a.Log.WarnContext(ctx, "audit", "action", action, "target", targetID, "err", err)
	}
}

// FanOutMessage sends a message.* WS event and audits which members were
// subscribed to the room to receive it.
func (a *App) FanOutMessage(ctx context.Context, event, roomID string, msg model.Message) {
	a.Notify.ToRoom(roomID, NewEnvelope(ctx, event, roomID, map[string]any{"message": msg}))
	ctx = context.WithoutCancel(ctx)
	members, _, err := a.Store.RoomMemberIDs(ctx, roomID)
	if err != nil {
		a.Log.WarnContext(ctx, "audit: member lookup", "room", roomID, "err", err)
		return
	}
	subscribers := []string{}
	for _, uid := range members {
		if a.Notify.SubscribedToRoom(uid, roomID) {
			subscribers = append(subscribers, uid)
		}
	}
	a.audit(ctx, "", "notification.websocket", "message", msg.ID,
		map[string]any{"event": event, "room_id": roomID, "subscribers": subscribers})
}

// NotifyNewMessage starts push fan-out and records each member's email digest
// standing. Async: neither may delay the send response (ADR-003).
func (a *App) NotifyNewMessage(ctx context.Context, roomID, messageID, authorID string, mentioned []string) {
	ctx = context.WithoutCancel(ctx)
	if a.Sender != nil {
		go a.Sender.NotifyMessage(ctx, roomID, messageID, authorID, mentioned)
	}
	if a.Digest != nil {
		go a.Digest.auditQueued(ctx, roomID, messageID, authorID, mentioned)
	}
}

// auditQueued writes one notification.email row per message: who will be
// mailed if it stays unread, and why everyone else will not.
func (d *DigestService) auditQueued(ctx context.Context, roomID, messageID, authorID string, mentioned []string) {
	members, err := d.App.Store.EmailRecipients(ctx, roomID, authorID)
	if err != nil {
		d.App.Log.WarnContext(ctx, "audit: email recipients", "room", roomID, "err", err)
		return
	}
	_, roomType, err := d.App.Store.RoomMemberIDs(ctx, roomID)
	if err != nil {
		d.App.Log.WarnContext(ctx, "audit: room type", "room", roomID, "err", err)
		return
	}
	_, available := d.tracked(ctx)
	mention := map[string]bool{}
	for _, id := range mentioned {
		mention[id] = true
	}
	out := []map[string]any{}
	for _, m := range members {
		mode, err := d.App.Store.MemberNotifModeWithDefault(ctx, m.UserID, roomID)
		if err != nil {
			mode = "mentions"
		}
		outcome := "queued"
		switch {
		case !available:
			outcome = "email_unavailable" // no Postmark provider or no ORIGIN
		case !m.Enabled:
			outcome = "user_disabled"
		case m.DelayMinutes == nil:
			outcome = "not_opted_in"
		case m.DisabledReason != nil:
			outcome = "turned_off_" + *m.DisabledReason
		case !m.Confirmed:
			outcome = "not_confirmed"
		case m.Email == nil || m.DigestEmail == nil || *m.Email != *m.DigestEmail:
			outcome = "address_changed"
		case !push.WantsPush(mode, roomType == "direct", mention[m.UserID]):
			outcome = "preference_" + mode
		}
		r := map[string]any{"user_id": m.UserID, "outcome": outcome}
		if outcome == "queued" {
			r["delay_minutes"] = *m.DelayMinutes
		}
		out = append(out, r)
	}
	d.App.audit(ctx, "", "notification.email", "message", messageID,
		map[string]any{"room_id": roomID, "recipients": out})
}

// auditSkip records why a due message was not mailed.
func (d *DigestService) auditSkip(ctx context.Context, userID, messageID, reason string) {
	if err := d.App.Store.AuditEmailSkip(ctx, messageID, userID, reason); err != nil {
		d.App.Log.WarnContext(ctx, "audit: email skip", "message", messageID, "err", err)
	}
}
