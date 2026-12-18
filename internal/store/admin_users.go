package store

import (
	"context"
	"strings"
	"time"
)

// ListUsersPage pages real accounts (shadow '!' accounts excluded) filtered by
// a substring of username, display name or email. total ignores paging.
func (s *Store) ListUsersPage(ctx context.Context, q string, limit, offset int) ([]UserRow, int, error) {
	pat := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
	const where = `u.password_hash <> '!' AND (u.username ILIKE $1 OR u.display_name ILIKE $1 OR COALESCE(u.email,'') ILIKE $1)`
	var total int
	if err := s.Q.QueryRow(ctx, `SELECT count(*) FROM users u WHERE `+where, pat).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.Q.Query(ctx, `SELECT `+userCols+` FROM users u WHERE `+where+
		` ORDER BY u.username LIMIT $2 OFFSET $3`, pat, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []UserRow
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, u)
	}
	return out, total, rows.Err()
}

// LockEnabledAdmins row-locks every enabled admin (serializes last-admin
// checks across concurrent transactions) and returns how many there are.
func (s *Store) LockEnabledAdmins(ctx context.Context) (int, error) {
	rows, err := s.Q.Query(ctx, `SELECT id FROM users WHERE role = 'admin' AND enabled FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

func (s *Store) SetUserRole(ctx context.Context, id, role string) error {
	_, err := s.Q.Exec(ctx, `UPDATE users SET role = $2::user_role, updated_at = now() WHERE id = $1`, id, role)
	return err
}

func (s *Store) CountActiveSessions(ctx context.Context, userID string) (n int, err error) {
	err = s.Q.QueryRow(ctx,
		`SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > now()`,
		userID).Scan(&n)
	return
}

// CountAuditSince counts an actor's entries of one action since t.
func (s *Store) CountAuditSince(ctx context.Context, actorID, action string, since time.Time) (n int, err error) {
	err = s.Q.QueryRow(ctx,
		`SELECT count(*) FROM audit_log WHERE actor_user_id = $1 AND action = $2 AND created_at > $3`,
		actorID, action, since).Scan(&n)
	return
}

type AuditRow struct {
	ID         string
	CreatedAt  time.Time
	ActorID    *string
	ActorName  *string
	Action     string
	TargetType string
	TargetID   string
	Detail     []byte
	IP         *string
}

// ListAudit returns newest-first entries older than the (before, beforeID)
// cursor (keyset on created_at, id); empty filters match everything. Without
// beforeID the cursor is the timestamp alone.
func (s *Store) ListAudit(ctx context.Context, action, actorID, targetID string, before *time.Time, beforeID string, limit int) ([]AuditRow, error) {
	rows, err := s.Q.Query(ctx, `
		SELECT a.id::text, a.created_at, a.actor_user_id::text, u.username, a.action,
		       a.target_type, a.target_id, a.detail::text, host(a.ip_address)
		FROM audit_log a LEFT JOIN users u ON u.id = a.actor_user_id
		WHERE ($1 = '' OR a.action = $1)
		  AND ($2 = '' OR a.actor_user_id::text = $2)
		  AND ($3 = '' OR a.target_id = $3)
		  AND ($4::timestamptz IS NULL
		       OR a.created_at < $4
		       OR ($5 <> '' AND a.created_at = $4 AND a.id::text < $5))
		ORDER BY a.created_at DESC, a.id DESC LIMIT $6`,
		action, actorID, targetID, before, beforeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var detail string
		if err := rows.Scan(&r.ID, &r.CreatedAt, &r.ActorID, &r.ActorName, &r.Action,
			&r.TargetType, &r.TargetID, &detail, &r.IP); err != nil {
			return nil, err
		}
		r.Detail = []byte(detail)
		out = append(out, r)
	}
	return out, rows.Err()
}
