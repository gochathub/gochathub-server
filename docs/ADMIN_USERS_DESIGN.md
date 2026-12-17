# Web admin: user management — design

Status: design, not implemented. Decision record to append on implementation: ADR-030.

## Decisions (from requirements discovery)

- Admin only, browser **session** only (`p.Kind == "session"`; API tokens get 403).
- v1 actions: list/search (server paging), view, enable/disable, role change, admin-set password, 2FA reset, passkey reset, hard delete, view/edit notification prefs, audit log viewer.
- Re-auth (admin password in the request body, plus TOTP/backup code when the admin has 2FA): role change, delete, password/2FA/passkey reset. Enable/disable and notification edits do not re-auth.
- Server rejects (409): self-demote, self-disable, self-delete, and any action that would remove the last enabled admin.
- Every action is audited. The affected user is emailed on every action, best effort: mail off, no address, or send failure never blocks the action.
- Out of v1: direct create (use `/admin/signup-invites`), emailed reset link, forced password change.

## Existing code reused

| Need | Reuse |
|---|---|
| Mutations | `UserService.SetEnabled/SetPassword/DeleteUser`, `AuthService.ResetTOTP/RemovePasskeys` (today CLI-only, username-keyed, actor `""`) |
| Re-auth | password + `checkSecondFactor` logic duplicated in `DisableTOTP` and `BeginPasskeyRegistration` → extract once as `AuthService.Reauth(ctx, p, password, code)` (a third caller justifies the helper) |
| Admin gate | `SignupInviteService.admin` pattern: `p.IsAdmin()` else `ErrForbidden` |
| Mail | `service.Mailer` (`Enabled`, `Send` with 15 s timeout) as in `SignupInviteService.send` |
| Audit | `Store.Audit(actor, action, targetType, targetID, detail, ip)`; `audit_log` already has actor/action/target/detail/ip and indexes on `created_at`, `(action, created_at)` |
| Notif prefs | `Store.SetNotifMode/ListNotifModes` (already userID-keyed) |
| Error mapping | `a.mapError` (`ErrForbidden` 403, `ErrConflict` 409, `ErrUnauthorized` 401) |

## Service layer

New `internal/service/admin_users.go`: `AdminUserService{App, Auth, Mail}`. Each method takes `Principal`, calls `admin(p)`, then the shared mutation.

CLI methods keep their signatures and become thin wrappers over unexported by-ID functions that take an `actorID` (`""` = CLI/system). The guardrails (self, last admin) run only when `actorID != ""`: the CLI is the recovery path and stays unrestricted.

```go
type AdminUserService struct{ App *App; Auth *AuthService; Mail Mailer }

List(ctx, p, q string, limit, offset int) (AdminUserPage, error)
Get(ctx, p, userID string) (AdminUserDetail, error)
SetEnabled(ctx, p, userID string, enabled bool) error
SetRole(ctx, p, userID, role string, ra Reauth) error       // user|moderator|admin
SetPassword(ctx, p, userID, newPassword string, ra Reauth) error
ResetTOTP(ctx, p, userID string, ra Reauth) error
ResetPasskeys(ctx, p, userID string, ra Reauth) (int64, error)
Delete(ctx, p, userID string, ra Reauth) error
SetNotifMode(ctx, p, userID string, roomID *string, mode string) error
SetDigestDelay(ctx, p, userID string, delay int) error
DisableDigest(ctx, p, userID string) error
Audit(ctx, p, f AuditFilter) (AuditPage, error)

type Reauth struct{ Password, Code string }
```

### Guard rules (single `guard` helper, run before every mutation)

1. Target must exist, must not be a shadow account (`password_hash = '!'`) → 404 for shadows. Setting a password on one would make a bridge account loginable.
2. Role changes are limited to `user|moderator|admin`; a `bot` target is rejected (400).
3. Self-demote, self-disable, self-delete → 409.
4. Last-admin: demote, disable or delete of an enabled admin when `CountEnabledAdmins() == 1` → 409. Runs inside `WithTx` with `SELECT id FROM users WHERE role='admin' AND enabled FOR UPDATE`, so two admins can't remove each other concurrently.
5. Re-auth failures return 401 and are audited (`admin.reauth_failed`). The login brute-force bucket (`loginRate`, as `signupGuard`) covers the re-auth endpoints, so a stolen admin session can't be used to guess the password.

### Notices

`notify(ctx, targetID, subject, body)`: skipped when mail is off or the user has no email; sends after the transaction commits; on failure logs and writes an `admin.notice_failed` audit row. Bodies name the action and acting admin's display name and never contain secrets (not the new password). Notices for notification-pref edits are rate-collapsed per request, not per mode.

## HTTP API

All routes use `a.chain(true, …)`; the handler rejects `p.Kind != "session"` and non-admins with 403. Re-auth routes carry `{password, code}` in the JSON body, as `DELETE /users/me/2fa` already does.

| Route | Body | Result |
|---|---|---|
| `GET /admin/users?q=&limit=&offset=` | | `AdminUserPage{items,total}`; `q` = ILIKE on username/display_name/email; limit ≤ 100, default 50; shadows excluded |
| `GET /admin/users/{userId}` | | `AdminUserDetail` |
| `PATCH /admin/users/{userId}` | `{enabled}` | 200 `AdminUser` |
| `PUT /admin/users/{userId}/role` | `{role, password, code}` | 200 `AdminUser` |
| `PUT /admin/users/{userId}/password` | `{new_password, password, code}` | 204; revokes the target's sessions |
| `DELETE /admin/users/{userId}/2fa` | `{password, code}` | 204; revokes sessions |
| `DELETE /admin/users/{userId}/passkeys` | `{password, code}` | 200 `{removed}`; revokes sessions |
| `DELETE /admin/users/{userId}` | `{password, code}` | 204 |
| `POST /admin/users/{userId}/notifications` | `{room_id?, mode}` | 204 (mirror of the self route) |
| `PUT /admin/users/{userId}/email-digest` | `{delay}` | 200 |
| `DELETE /admin/users/{userId}/email-digest` | | 204 |
| `GET /admin/audit?action=&actor=&target=&before=&limit=` | | `AuditPage{items,next_before}`; keyset on `(created_at,id)` |

Schemas (OpenAPI first, `scripts/contract-check.py` enforces parity):

- `AdminUser`: id, username, display_name, email, role, enabled, created_at, last_seen_at.
- `AdminUserDetail`: `AdminUser` + totp_enabled, passkey_count, session_count, notif_modes[], digest{enabled, delay}.
- `Reauth`: password (required), code (required iff the admin has 2FA).
- `AuditEntry`: id, created_at, actor{id,username}|null, action, target_type, target_id, detail, ip.

The digest email address is **not** admin-editable: setting it needs the target's confirmation link (ADR-029). The admin can change delay and disable only.

## Schema

No table changes. One additive migration `012_audit_target_idx.sql`: `CREATE INDEX audit_log_target_idx ON audit_log (target_id, created_at);` for the per-user filter. Non-destructive.

## Audit actions

`admin.user.enable|disable|role|passwd|2fa_reset|passkey_reset|delete|notif_set|digest_set|digest_disable`, `admin.reauth_failed`, `admin.notice_failed`. `detail` carries before/after for role (`{"from":"user","to":"moderator"}`) and the mode/room for notification edits. Delete records the username in `detail` since the target row is gone. The existing CLI actions (`user.passwd`, …) stay as is.

## Webui (`../gochatwebui`)

- `AdminView` gains **Users** and **Audit** sections beside Interface / Mail / Signup invites.
- `UsersAdmin.vue`: debounced search, paged table, row opens a detail drawer with the actions. Invite-user button links to the Signup invites section.
- `ReauthDialog.vue`: password field, plus a code field when `me` has 2FA enabled; used by role/password/2FA/passkey/delete. Delete additionally requires typing the username.
- `AuditAdmin.vue`: filter by action/user, "load more" via `next_before`.
- The admin-set password is typed by the admin; the UI says the user's sessions are revoked.
- Regenerate `schema.d.ts` after the contract lands, then prettier (per CLAUDE.md).

## Tests (boundaries first)

- 403 for: unauthenticated, user, moderator, admin via API token, on every `/admin/users*` and `/admin/audit` route.
- Re-auth: wrong password 401; 2FA admin without/with wrong code 401; correct → proceeds; failures audited and rate limited.
- Guards: self-demote/disable/delete 409; last-admin 409 including two concurrent demotions; shadow target 404; bot role change 400.
- Effects: disable/password/2FA/passkey/delete revoke the target's sessions; deleting cascades as the CLI does.
- Notices: sent via a fake Mailer; mail off → action succeeds, no send; send failure → action succeeds, `admin.notice_failed` row; the password never appears in a body.
- Audit: one row per action with the right actor; viewer filters and keyset paging.
- CLI regression: existing CLI behaviour unchanged (no guards for actor `""`).
- `go test ./...` including `./scripts/` contract check; the integration suite needs `TEST_DATABASE_URL`.

## Open verification items for implementation

1. A disabled/deleted user's open WebSocket: confirm the hub drops it; if not, disconnect on disable/delete.
2. API tokens of a disabled user: `SessionByTokenHash` filters `u.enabled` (store/auth.go:96); confirm `APITokenByHash` does too.
3. `GET /users/me` exposes whether the admin has 2FA, which the re-auth dialog needs; add the field if it does not.
4. Hard delete of a user who owns rooms or uploaded attachments: confirm the cascade and S3 object cleanup behave as intended before exposing it over HTTP (no test covers `DeleteUser` today).
