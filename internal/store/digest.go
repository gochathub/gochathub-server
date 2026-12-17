package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// DigestSettings is one user's email-digest opt-in (docs/EMAIL_DIGEST_DESIGN.md).
type DigestSettings struct {
	UserID         string
	DelayMinutes   int
	Email          string
	ConfirmedAt    *time.Time
	DisabledReason *string
}

func (s *Store) DigestSettingsByUser(ctx context.Context, userID string) (DigestSettings, error) {
	var d DigestSettings
	err := s.Q.QueryRow(ctx, `
		SELECT user_id::text, delay_minutes, email, confirmed_at, disabled_reason
		FROM email_digest_settings WHERE user_id = $1`, userID,
	).Scan(&d.UserID, &d.DelayMinutes, &d.Email, &d.ConfirmedAt, &d.DisabledReason)
	return d, err
}

// ResetDigestSettings stores a fresh, unconfirmed opt-in (new address, new
// token). Any earlier confirmation or bounce flag is dropped.
func (s *Store) ResetDigestSettings(ctx context.Context, userID string, delay int, email, confirmHash string, expires time.Time) error {
	_, err := s.Q.Exec(ctx, `
		INSERT INTO email_digest_settings (user_id, delay_minutes, email, confirm_hash, confirm_expires)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id) DO UPDATE SET delay_minutes = $2, email = $3, confirm_hash = $4,
			confirm_expires = $5, confirmed_at = NULL, disabled_reason = NULL, updated_at = now()`,
		userID, delay, email, confirmHash, expires)
	return err
}

// SetDigestDelay changes only the delay of an existing opt-in.
func (s *Store) SetDigestDelay(ctx context.Context, userID string, delay int) error {
	_, err := s.Q.Exec(ctx, `UPDATE email_digest_settings SET delay_minutes = $2, updated_at = now() WHERE user_id = $1`, userID, delay)
	return err
}

func (s *Store) DeleteDigestSettings(ctx context.Context, userID string) error {
	_, err := s.Q.Exec(ctx, `DELETE FROM email_digest_settings WHERE user_id = $1`, userID)
	return err
}

// ConfirmDigest consumes a confirmation token and returns its user.
// Unknown, used and expired tokens are all ErrNotFound.
func (s *Store) ConfirmDigest(ctx context.Context, tokenHash string) (string, error) {
	var uid string
	err := s.Q.QueryRow(ctx, `
		UPDATE email_digest_settings SET confirmed_at = now(), confirm_hash = NULL, confirm_expires = NULL, updated_at = now()
		WHERE confirm_hash = $1 AND confirm_expires > now()
		RETURNING user_id::text`, tokenHash).Scan(&uid)
	return uid, err
}

// DisableDigest turns the opt-in off after a bounce or complaint; the user
// must reconfirm to resume.
func (s *Store) DisableDigest(ctx context.Context, userID, reason string) error {
	_, err := s.Q.Exec(ctx, `
		UPDATE email_digest_settings SET confirmed_at = NULL, disabled_reason = $2, updated_at = now()
		WHERE user_id = $1`, userID, reason)
	return err
}

// DigestMsg is one unread, eligible-by-time message of an opted-in user.
type DigestMsg struct {
	UserID, Email       string
	RoomID, RoomType    string
	RoomName            string
	MessageID, AuthorID string
	AuthorName          string
	Mentioned           bool
	CreatedAt           time.Time
}

// DigestMessages returns unread messages that have waited out their user's
// delay, for confirmed opted-in users who were not seen in the last 5 minutes.
// Messages already covered by an earlier digest, and rooms inside the cooldown
// (unless the user read there since), are left out. Per-message push policy is
// applied by the caller. Messages older than 24 h or than the confirmation
// never qualify, so enabling the feature does not mail backlog.
func (s *Store) DigestMessages(ctx context.Context, cooldown time.Duration) ([]DigestMsg, error) {
	rows, err := s.Q.Query(ctx, `
		SELECT s.user_id::text, u.email, ms.room_id::text, r.type::text, COALESCE(r.name, ''),
			ms.id::text, ms.author_id::text, COALESCE(NULLIF(au.display_name, ''), au.username),
			EXISTS (SELECT 1 FROM message_mentions mm WHERE mm.message_id = ms.id AND mm.mentioned_user_id = s.user_id),
			ms.created_at
		FROM email_digest_settings s
		JOIN users u ON u.id = s.user_id AND u.enabled AND u.email = s.email
		JOIN message_receipts mr ON mr.user_id = s.user_id AND mr.read_at IS NULL
		JOIN messages ms ON ms.id = mr.message_id AND ms.deleted_at IS NULL AND ms.author_id <> s.user_id
		JOIN rooms r ON r.id = ms.room_id
		JOIN users au ON au.id = ms.author_id
		WHERE s.confirmed_at IS NOT NULL AND s.disabled_reason IS NULL
		  AND ms.created_at <= now() - make_interval(mins => s.delay_minutes)
		  AND ms.created_at >= greatest(s.confirmed_at, now() - interval '24 hours')
		  AND (u.last_seen_at IS NULL OR u.last_seen_at < now() - interval '5 minutes')
		  AND NOT EXISTS (
		      SELECT 1 FROM email_digests d
		      WHERE d.user_id = s.user_id AND d.room_id = ms.room_id AND d.kind = 'digest'
		        AND (d.sent_at >= ms.created_at
		             OR (d.sent_at > now() - make_interval(secs => $1)
		                 AND NOT EXISTS (
		                     SELECT 1 FROM message_receipts rr JOIN messages m2 ON m2.id = rr.message_id
		                     WHERE rr.user_id = s.user_id AND m2.room_id = ms.room_id AND rr.read_at > d.sent_at))))
		ORDER BY s.user_id, ms.room_id, ms.created_at`, cooldown.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DigestMsg
	for rows.Next() {
		var m DigestMsg
		if err := rows.Scan(&m.UserID, &m.Email, &m.RoomID, &m.RoomType, &m.RoomName,
			&m.MessageID, &m.AuthorID, &m.AuthorName, &m.Mentioned, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DigestRow is one outbound mail (digest or confirmation) and its fate.
type DigestRow struct {
	ID, UserID  string
	RoomID      *string
	Kind        string
	UnreadCount int
	ProviderID  *string
	Status      string
	SentAt      time.Time
}

// InsertDigest records the mail before it is sent, so a crash mid-send never
// causes a second mail (at-most-once).
func (s *Store) InsertDigest(ctx context.Context, d DigestRow) error {
	_, err := s.Q.Exec(ctx, `
		INSERT INTO email_digests (id, user_id, room_id, kind, unread_count)
		VALUES ($1, $2, $3, $4, $5)`, d.ID, d.UserID, d.RoomID, d.Kind, d.UnreadCount)
	return err
}

// SetDigestSent stores the provider's message id and starts verification.
func (s *Store) SetDigestSent(ctx context.Context, id, providerID string) error {
	_, err := s.Q.Exec(ctx, `UPDATE email_digests SET provider_id = $2, status = 'pending' WHERE id = $1`, id, providerID)
	return err
}

// SetDigestResult records a terminal status; detail is bounded by the caller.
func (s *Store) SetDigestResult(ctx context.Context, id, status, detail string) error {
	_, err := s.Q.Exec(ctx, `
		UPDATE email_digests SET status = $2, detail = NULLIF($3, ''), checked_at = now() WHERE id = $1`, id, status, detail)
	return err
}

// PendingDigests lists sent mails to check, oldest first: 'pending' ones past
// the settle time, plus 'delivered' ones from the last 7 days (a spam complaint
// arrives after delivery): every 30 min on day one, every 6 h after that.
// Pending first so a delivered backlog cannot starve fresh mails.
func (s *Store) PendingDigests(ctx context.Context, settle time.Duration, limit int) ([]DigestRow, error) {
	return s.digestRows(ctx, `
		SELECT id::text, user_id::text, room_id::text, kind, unread_count, provider_id, status, sent_at
		FROM email_digests
		WHERE (status = 'pending' AND sent_at < now() - make_interval(secs => $1))
		   OR (status = 'delivered' AND sent_at > now() - interval '7 days'
		       AND checked_at < now() - CASE WHEN sent_at > now() - interval '24 hours'
		                                     THEN interval '30 minutes' ELSE interval '6 hours' END)
		ORDER BY (status = 'pending') DESC, sent_at LIMIT $2`, settle.Seconds(), limit)
}

// TouchDigest stamps a re-check that changed nothing.
func (s *Store) TouchDigest(ctx context.Context, id string) error {
	_, err := s.Q.Exec(ctx, `UPDATE email_digests SET checked_at = now() WHERE id = $1`, id)
	return err
}

// CountDigests counts a user's mails of one kind since a time (rate limit).
func (s *Store) CountDigests(ctx context.Context, userID, kind string, since time.Time) (int, error) {
	var n int
	err := s.Q.QueryRow(ctx, `SELECT count(*) FROM email_digests WHERE user_id = $1 AND kind = $2 AND sent_at >= $3`,
		userID, kind, since).Scan(&n)
	return n, err
}

// FailStaleDigests marks mails stuck in 'sending' (crash between insert and
// send) as failed and returns them.
func (s *Store) FailStaleDigests(ctx context.Context, age time.Duration) ([]DigestRow, error) {
	return s.digestRows(ctx, `
		UPDATE email_digests SET status = 'failed', detail = 'send did not complete', checked_at = now()
		WHERE status = 'sending' AND sent_at < now() - make_interval(secs => $1)
		RETURNING id::text, user_id::text, room_id::text, kind, unread_count, provider_id, status, sent_at`, age.Seconds())
}

func (s *Store) digestRows(ctx context.Context, q string, args ...any) ([]DigestRow, error) {
	rows, err := s.Q.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DigestRow
	for rows.Next() {
		var d DigestRow
		if err := rows.Scan(&d.ID, &d.UserID, &d.RoomID, &d.Kind, &d.UnreadCount, &d.ProviderID, &d.Status, &d.SentAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AlertDue throttles config-class mail alerts: true at most once per `every`
// per cause. count is the number of failures the alert covers (this one plus
// those suppressed since the last alert).
func (s *Store) AlertDue(ctx context.Context, cause string, every time.Duration) (due bool, count int, err error) {
	err = s.WithTx(ctx, func(tx *Store) error {
		var last time.Time
		var suppressed int
		qerr := tx.Q.QueryRow(ctx, `SELECT last_alert_at, suppressed_count FROM mail_alert_state WHERE cause = $1 FOR UPDATE`, cause).
			Scan(&last, &suppressed)
		switch {
		case errors.Is(qerr, pgx.ErrNoRows):
			due, count = true, 1
			_, e := tx.Q.Exec(ctx, `INSERT INTO mail_alert_state (cause, last_alert_at) VALUES ($1, now())
				ON CONFLICT (cause) DO UPDATE SET suppressed_count = mail_alert_state.suppressed_count + 1`, cause)
			return e
		case qerr != nil:
			return qerr
		case time.Since(last) >= every:
			due, count = true, suppressed+1
			_, e := tx.Q.Exec(ctx, `UPDATE mail_alert_state SET last_alert_at = now(), suppressed_count = 0 WHERE cause = $1`, cause)
			return e
		}
		_, e := tx.Q.Exec(ctx, `UPDATE mail_alert_state SET suppressed_count = suppressed_count + 1 WHERE cause = $1`, cause)
		return e
	})
	return due, count, err
}
