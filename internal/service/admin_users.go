package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gochathub/gochathub-server/internal/pwd"
	"github.com/gochathub/gochathub-server/internal/store"
)

// AdminUserService is the web twin of the CLI user commands (docs/ADMIN_USERS_DESIGN.md).
// Every method is admin + browser-session only; destructive ones re-authenticate.
type AdminUserService struct {
	App  *App
	Auth *AuthService
	Mail Mailer

	notices  sync.WaitGroup // in-flight notice mails
	reauthMu sync.Mutex     // serializes the re-auth throttle check
}

// Wait blocks until every queued notice mail has been tried (tests, shutdown).
func (s *AdminUserService) Wait() { s.notices.Wait() }

type Reauth struct{ Password, Code string }

type AdminUser struct {
	ID          string     `json:"id"`
	Username    string     `json:"username"`
	DisplayName string     `json:"display_name"`
	Email       string     `json:"email"`
	Role        string     `json:"role"`
	Enabled     bool       `json:"enabled"`
	CreatedAt   time.Time  `json:"created_at"`
	LastSeenAt  *time.Time `json:"last_seen_at"`
}

type AdminUserPage struct {
	Items []AdminUser `json:"items"`
	Total int         `json:"total"`
}

type AdminDigest struct {
	Enabled bool `json:"enabled"`
	Delay   int  `json:"delay"`
}

type AdminUserDetail struct {
	AdminUser
	TOTPEnabled  bool                 `json:"totp_enabled"`
	PasskeyCount int                  `json:"passkey_count"`
	SessionCount int                  `json:"session_count"`
	NotifModes   []store.NotifModeRow `json:"notif_modes"`
	Digest       *AdminDigest         `json:"digest"`
}

type AuditEntry struct {
	ID         string          `json:"id"`
	CreatedAt  time.Time       `json:"created_at"`
	Actor      *AuditActor     `json:"actor"`
	Action     string          `json:"action"`
	TargetType string          `json:"target_type"`
	TargetID   string          `json:"target_id"`
	Detail     json.RawMessage `json:"detail"`
	IP         *string         `json:"ip"`
}

type AuditActor struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

type AuditPage struct {
	Items        []AuditEntry `json:"items"`
	NextBefore   *time.Time   `json:"next_before"`
	NextBeforeID *string      `json:"next_before_id"` // tie-break for rows sharing a timestamp
}

func adminView(r store.UserRow) AdminUser {
	return AdminUser{ID: r.ID, Username: r.Username, DisplayName: r.DisplayName, Email: valueOf(r.Email),
		Role: r.Role, Enabled: r.Enabled, CreatedAt: r.CreatedAt, LastSeenAt: r.LastSeenAt}
}

// gate: admin on a browser session. Tokens never reach admin user routes.
func (s *AdminUserService) Gate(p Principal) error {
	if !p.IsAdmin() || p.Kind != "session" {
		return ErrForbidden
	}
	return nil
}

// target loads a real (non-shadow) account; shadows look nonexistent.
func (s *AdminUserService) target(ctx context.Context, userID string) (store.UserRow, error) {
	row, err := s.App.Store.UserByID(ctx, userID)
	if err != nil || row.PasswordHash == "!" {
		return store.UserRow{}, ErrNotFound
	}
	return row, nil
}

const (
	reauthMaxFailures = 5
	reauthWindow      = 10 * time.Minute
)

// reauth verifies the acting admin. After reauthMaxFailures bad attempts in
// reauthWindow it refuses even a correct password (429): the per-IP login
// bucket alone doesn't stop a stolen session guessing from many addresses.
func (s *AdminUserService) reauth(ctx context.Context, p Principal, ra Reauth) error {
	// ponytail: one process-wide lock so concurrent guesses can't all pass the
	// count before any failure is recorded; per-actor lock if admin traffic grows.
	s.reauthMu.Lock()
	defer s.reauthMu.Unlock()
	n, err := s.App.Store.CountAuditSince(ctx, p.UserID, "admin.reauth_failed", time.Now().Add(-reauthWindow))
	if err != nil {
		return err
	}
	if n >= reauthMaxFailures {
		return ErrTooMany
	}
	err = s.Auth.Reauth(ctx, p.UserID, ra.Password, ra.Code)
	if errors.Is(err, ErrUnauthorized) {
		_ = auditUser(ctx, s.App.Store, p, "admin.reauth_failed", p.UserID, []byte(`{}`))
	}
	return err
}

// auditUser records an admin action against a user, with the admin's IP.
func auditUser(ctx context.Context, st *store.Store, p Principal, action, targetID string, detail []byte) error {
	return st.Audit(ctx, p.UserID, action, "user", targetID, detail, p.IP)
}

// removesAdmin runs inside the tx: would taking admin power from the target
// leave no enabled admin? It locks the admin rows first, then re-reads the
// target, so the verdict never rests on a row loaded before the lock.
func removesAdmin(ctx context.Context, tx *store.Store, targetID string) error {
	n, err := tx.LockEnabledAdmins(ctx)
	if err != nil {
		return err
	}
	cur, err := tx.UserByID(ctx, targetID)
	if err != nil {
		return err
	}
	if cur.Role == "admin" && cur.Enabled && n <= 1 {
		return ErrConflict
	}
	return nil
}

func (s *AdminUserService) List(ctx context.Context, p Principal, q string, limit, offset int) (AdminUserPage, error) {
	if err := s.Gate(p); err != nil {
		return AdminUserPage{}, err
	}
	if limit < 1 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	rows, total, err := s.App.Store.ListUsersPage(ctx, q, limit, offset)
	if err != nil {
		return AdminUserPage{}, err
	}
	out := AdminUserPage{Items: make([]AdminUser, 0, len(rows)), Total: total}
	for _, r := range rows {
		out.Items = append(out.Items, adminView(r))
	}
	return out, nil
}

func (s *AdminUserService) Get(ctx context.Context, p Principal, userID string) (AdminUserDetail, error) {
	if err := s.Gate(p); err != nil {
		return AdminUserDetail{}, err
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return AdminUserDetail{}, err
	}
	st := s.App.Store
	d := AdminUserDetail{AdminUser: adminView(row)}
	if t, err := st.TOTPByUser(ctx, row.ID); err == nil {
		d.TOTPEnabled = t.Enabled
	} else if !errors.Is(err, store.ErrNotFound) {
		return d, err
	}
	pks, err := st.PasskeysByUser(ctx, row.ID)
	if err != nil {
		return d, err
	}
	d.PasskeyCount = len(pks)
	if d.SessionCount, err = st.CountActiveSessions(ctx, row.ID); err != nil {
		return d, err
	}
	if d.NotifModes, err = st.ListNotifModes(ctx, row.ID); err != nil {
		return d, err
	}
	if d.NotifModes == nil {
		d.NotifModes = []store.NotifModeRow{} // JSON [] not null (contract: array)
	}
	if ds, err := st.DigestSettingsByUser(ctx, row.ID); err == nil {
		d.Digest = &AdminDigest{Enabled: ds.ConfirmedAt != nil && ds.DisabledReason == nil, Delay: ds.DelayMinutes}
	} else if !errors.Is(err, store.ErrNotFound) {
		return d, err
	}
	return d, nil
}

func (s *AdminUserService) SetEnabled(ctx context.Context, p Principal, userID string, enabled bool) error {
	if err := s.Gate(p); err != nil {
		return err
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return err
	}
	if !enabled && row.ID == p.UserID {
		return ErrConflict
	}
	if row.Enabled == enabled {
		return nil // nothing changes: no audit row, no mail
	}
	action := "admin.user.enable"
	if !enabled {
		action = "admin.user.disable"
	}
	err = s.App.Store.WithTx(ctx, func(tx *store.Store) error {
		if !enabled {
			if err := removesAdmin(ctx, tx, row.ID); err != nil {
				return err
			}
		}
		if err := tx.SetUserEnabled(ctx, row.ID, enabled); err != nil {
			return err
		}
		if !enabled {
			if err := tx.RevokeUserSessions(ctx, row.ID); err != nil {
				return err
			}
		}
		return auditUser(ctx, tx, p, action, row.ID, []byte(`{}`))
	})
	if err == nil {
		if !enabled {
			s.dropSockets(row.ID)
		}
		s.notify(ctx, p, row, "Your account was "+map[bool]string{true: "enabled", false: "disabled"}[enabled])
	}
	return err
}

func (s *AdminUserService) SetRole(ctx context.Context, p Principal, userID, role string, ra Reauth) (AdminUser, error) {
	if err := s.Gate(p); err != nil {
		return AdminUser{}, err
	}
	switch role {
	case "user", "moderator", "admin":
	default:
		return AdminUser{}, bad("role must be user|moderator|admin")
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return AdminUser{}, err
	}
	if row.ID == p.UserID && role != "admin" {
		return AdminUser{}, ErrConflict
	}
	if err := s.reauth(ctx, p, ra); err != nil {
		return AdminUser{}, err
	}
	err = s.App.Store.WithTx(ctx, func(tx *store.Store) error {
		if role != "admin" {
			if err := removesAdmin(ctx, tx, row.ID); err != nil {
				return err
			}
		}
		if err := tx.SetUserRole(ctx, row.ID, role); err != nil {
			return err
		}
		detail, _ := json.Marshal(map[string]string{"from": row.Role, "to": role})
		return auditUser(ctx, tx, p, "admin.user.role", row.ID, detail)
	})
	if err != nil {
		return AdminUser{}, err
	}
	row.Role = role
	s.notify(ctx, p, row, "Your role was changed to "+role)
	return adminView(row), nil
}

func (s *AdminUserService) SetPassword(ctx context.Context, p Principal, userID, newPassword string, ra Reauth) error {
	if err := s.Gate(p); err != nil {
		return err
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return err
	}
	if n := len(newPassword); n < 8 || n > 128 {
		return bad("new password must be 8-128 characters")
	}
	if err := s.reauth(ctx, p, ra); err != nil {
		return err
	}
	hash, err := pwd.Hash(newPassword)
	if err != nil {
		return err
	}
	err = s.App.Store.WithTx(ctx, func(tx *store.Store) error {
		if err := tx.UpdateUserPassword(ctx, row.ID, hash); err != nil {
			return err
		}
		if err := tx.RevokeUserSessions(ctx, row.ID); err != nil {
			return err
		}
		return auditUser(ctx, tx, p, "admin.user.passwd", row.ID, []byte(`{}`))
	})
	if err == nil {
		s.dropSockets(row.ID)
		s.notify(ctx, p, row, "Your password was reset by an administrator; sign in with the password they gave you")
	}
	return err
}

func (s *AdminUserService) ResetTOTP(ctx context.Context, p Principal, userID string, ra Reauth) error {
	if err := s.Gate(p); err != nil {
		return err
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return err
	}
	if err := s.reauth(ctx, p, ra); err != nil {
		return err
	}
	err = s.App.Store.WithTx(ctx, func(tx *store.Store) error {
		if err := tx.DeleteTOTP(ctx, row.ID); err != nil {
			return err
		}
		if err := tx.RevokeUserSessions(ctx, row.ID); err != nil {
			return err
		}
		return auditUser(ctx, tx, p, "admin.user.2fa_reset", row.ID, []byte(`{}`))
	})
	if err == nil {
		s.dropSockets(row.ID)
		s.notify(ctx, p, row, "Your two-factor authentication was removed")
	}
	return err
}

func (s *AdminUserService) ResetPasskeys(ctx context.Context, p Principal, userID string, ra Reauth) (int64, error) {
	if err := s.Gate(p); err != nil {
		return 0, err
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return 0, err
	}
	if err := s.reauth(ctx, p, ra); err != nil {
		return 0, err
	}
	var n int64
	err = s.App.Store.WithTx(ctx, func(tx *store.Store) error {
		var err error
		if n, err = tx.DeleteUserPasskeys(ctx, row.ID); err != nil {
			return err
		}
		if err := tx.RevokeUserSessions(ctx, row.ID); err != nil {
			return err
		}
		return auditUser(ctx, tx, p, "admin.user.passkey_reset", row.ID, []byte(`{}`))
	})
	if err == nil {
		s.dropSockets(row.ID)
		s.notify(ctx, p, row, "Your passkeys were removed")
	}
	return n, err
}

func (s *AdminUserService) Delete(ctx context.Context, p Principal, userID string, ra Reauth) error {
	if err := s.Gate(p); err != nil {
		return err
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return err
	}
	if row.ID == p.UserID {
		return ErrConflict
	}
	if err := s.reauth(ctx, p, ra); err != nil {
		return err
	}
	err = s.App.Store.WithTx(ctx, func(tx *store.Store) error {
		if err := removesAdmin(ctx, tx, row.ID); err != nil {
			return err
		}
		if err := tx.RevokeUserSessions(ctx, row.ID); err != nil {
			return err
		}
		if err := tx.DeleteUser(ctx, row.ID); err != nil {
			return err
		}
		detail, _ := json.Marshal(map[string]string{"username": row.Username})
		return auditUser(ctx, tx, p, "admin.user.delete", row.ID, detail)
	})
	if store.IsFKViolation(err) {
		// messages, revisions, rooms and webhooks reference the user with
		// RESTRICT (history is kept); the whole tx rolled back. Disable instead.
		return ErrConflict
	}
	if err == nil {
		s.dropSockets(row.ID)
		s.notify(ctx, p, row, "Your account was deleted")
	}
	return err
}

// dropSockets closes the user's open WebSockets; sessions are already revoked.
func (s *AdminUserService) dropSockets(userID string) {
	if s.App.Notify != nil {
		s.App.Notify.DropUser(userID)
	}
}

func (s *AdminUserService) SetNotifMode(ctx context.Context, p Principal, userID string, roomID *string, mode string) error {
	if err := s.Gate(p); err != nil {
		return err
	}
	switch mode {
	case "all", "mentions", "directs", "never":
	default:
		return bad("mode must be all|mentions|directs|never")
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return err
	}
	err = s.App.Store.WithTx(ctx, func(tx *store.Store) error {
		if err := tx.SetNotifMode(ctx, row.ID, roomID, mode); err != nil {
			return err
		}
		detail, _ := json.Marshal(map[string]any{"room_id": roomID, "mode": mode})
		return auditUser(ctx, tx, p, "admin.user.notif_set", row.ID, detail)
	})
	if err == nil {
		s.notify(ctx, p, row, "An administrator changed your notification settings")
	}
	return err
}

func (s *AdminUserService) DisableDigest(ctx context.Context, p Principal, userID string) error {
	if err := s.Gate(p); err != nil {
		return err
	}
	row, err := s.target(ctx, userID)
	if err != nil {
		return err
	}
	err = s.App.Store.WithTx(ctx, func(tx *store.Store) error {
		if err := tx.DisableDigest(ctx, row.ID, "admin"); err != nil {
			return err
		}
		return auditUser(ctx, tx, p, "admin.user.digest_disable", row.ID, []byte(`{}`))
	})
	if err == nil {
		s.notify(ctx, p, row, "An administrator turned off your email digest")
	}
	return err
}

func (s *AdminUserService) Audit(ctx context.Context, p Principal, action, actorID, targetID string, before *time.Time, beforeID string, limit int) (AuditPage, error) {
	if err := s.Gate(p); err != nil {
		return AuditPage{}, err
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	rows, err := s.App.Store.ListAudit(ctx, action, actorID, targetID, before, beforeID, limit)
	if err != nil {
		return AuditPage{}, err
	}
	out := AuditPage{Items: make([]AuditEntry, 0, len(rows))}
	for _, r := range rows {
		e := AuditEntry{ID: r.ID, CreatedAt: r.CreatedAt, Action: r.Action, TargetType: r.TargetType,
			TargetID: r.TargetID, Detail: r.Detail, IP: r.IP}
		if r.ActorID != nil && r.ActorName != nil {
			e.Actor = &AuditActor{ID: *r.ActorID, Username: *r.ActorName}
		}
		out.Items = append(out.Items, e)
	}
	if len(rows) == limit {
		last := rows[len(rows)-1]
		out.NextBefore, out.NextBeforeID = &last.CreatedAt, &last.ID
	}
	return out, nil
}

// notify emails the affected user; best effort. Mail off or no address skips
// silently; a failed send is logged and audited, never blocks the action.
func (s *AdminUserService) notify(ctx context.Context, p Principal, target store.UserRow, what string) {
	if s.Mail == nil || target.Email == nil || !s.Mail.Enabled(ctx) {
		return
	}
	m := Mail{
		To:      *target.Email,
		Subject: "Account change on goChatHub",
		Body: fmt.Sprintf("%s.\n\nThis was done by an administrator (%s). If you did not expect it, contact your server admin.\n",
			what, p.Username),
	}
	// Sent in the background: a slow mail provider must not hold the admin's
	// request. The request context is detached because it ends with the response.
	ctx = context.WithoutCancel(ctx)
	s.notices.Add(1)
	go func() {
		defer s.notices.Done()
		mctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := s.Mail.Send(mctx, m); err != nil {
			s.App.Log.ErrorContext(ctx, "admin user notice", "user", target.ID, "err", err)
			_ = auditUser(ctx, s.App.Store, p, "admin.notice_failed", target.ID, []byte(`{}`))
		}
	}()
}
