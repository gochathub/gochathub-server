package store

import (
	"context"
	"encoding/json"
)

// AuditJSON writes a system or user audit row with a marshalled detail.
func (s *Store) AuditJSON(ctx context.Context, actorUserID, action, targetType, targetID string, detail any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return s.Audit(ctx, actorUserID, action, targetType, targetID, raw, nil)
}

// AuditEmailSkip records why a recipient got no digest for a message, once per
// (message, recipient, reason): the worker re-evaluates every minute.
func (s *Store) AuditEmailSkip(ctx context.Context, messageID, userID, reason string) error {
	_, err := s.Q.Exec(ctx, `
		INSERT INTO audit_log (action, target_type, target_id, detail)
		SELECT 'notification.email_skipped', 'message', $1::text,
		       jsonb_build_object('user_id', $2::text, 'reason', $3::text)
		WHERE NOT EXISTS (
			SELECT 1 FROM audit_log WHERE target_id = $1 AND action = 'notification.email_skipped'
			  AND detail->>'user_id' = $2 AND detail->>'reason' = $3)`,
		messageID, userID, reason)
	return err
}

// EmailRecipient is a room member as seen by the email digest at send time.
type EmailRecipient struct {
	UserID             string
	Enabled            bool
	Email, DigestEmail *string
	DelayMinutes       *int // nil = never opted in
	Confirmed          bool
	DisabledReason     *string
}

// EmailRecipients lists the room's members who could be mailed (not the
// author, not '!' shadow or bot accounts) with their digest settings.
func (s *Store) EmailRecipients(ctx context.Context, roomID, authorID string) ([]EmailRecipient, error) {
	rows, err := s.Q.Query(ctx, `
		SELECT u.id::text, u.enabled, u.email, d.email, d.delay_minutes, d.confirmed_at IS NOT NULL, d.disabled_reason
		FROM room_members rm
		JOIN users u ON u.id = rm.user_id AND u.password_hash <> '!'
		LEFT JOIN email_digest_settings d ON d.user_id = u.id
		WHERE rm.room_id = $1 AND u.id <> $2`, roomID, authorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EmailRecipient
	for rows.Next() {
		var r EmailRecipient
		if err := rows.Scan(&r.UserID, &r.Enabled, &r.Email, &r.DigestEmail, &r.DelayMinutes, &r.Confirmed, &r.DisabledReason); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
