# Email digest for unread messages — design

Status: implemented (ADR-029), server, web and Android. Deviations from the first draft of this file: the worker, settings API and alerts live in `internal/service` (`DigestService`, files `digest.go`, `digest_worker.go`) instead of a new package, because the HTTP layer must reach them through `App` and a separate package would import-cycle; room links are `<ORIGIN>/chat/<room id>/`; a missing email address is a 400, not a 409; delivered mails are re-polled for 7 days (30 min on day one, 6 h after) so a later spam complaint is caught.

## Scope (agreed)

- Trigger: a message addressed to the user is still unread after the user's delay (off / 5 / 15 / 30 / 60 min; default off).
- Eligibility: same policy as push — `wantsPush(mode, isDirect, mentioned)` with per-room overrides.
- Suppression: no email while the user has any WS connection, or `users.last_seen_at` is within 5 min.
- Content: no message text. Room name, unread count, sender display names, link.
- Batching: one digest per (user, room). Next digest for the same room only after the user read something there, or the 1 h cooldown passed.
- Opt-in check: enabling sends a confirmation email; digests start after the link is clicked.
- Provider: Postmark only, stream `chat-digests`, open and link tracking off.
- Verification: poll `GET /messages/outbound/{id}/details`.
- Bounce: setting turned off, confirmation cleared, reason shown in settings.
- Stuck pending after 1 h: status `unknown`; does not block the cooldown.

## Existing pieces reused

| Need | Reuse |
|---|---|
| Unread per user | `message_receipts` (seeded per member at send by `SeedReceipts`; author's row pre-read). Partial index `message_receipts_unread_idx (user_id) INCLUDE (message_id) WHERE read_at IS NULL` (migration 010). |
| Mentions | `message_mentions (message_id, mentioned_user_id)` |
| Push policy | `push.wantsPush` (export it, or move to a tiny shared func) + `Store.MemberNotifModeWithDefault` |
| Online | `service.Notifier.Connected(userID)` (hub, any socket) |
| Mail transport | `service.MailSettings` (active provider, sealed secrets, `NewSender`) |
| Loop | same pattern as `rcbridge.Bridge.Run` (ticker, started from `internal/cli` serve) |

## Data model — migration `011_email_digest.sql`

```sql
CREATE TABLE email_digest_settings (
    user_id          uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    delay_minutes    smallint NOT NULL CHECK (delay_minutes IN (5,15,30,60)),
    email            text NOT NULL,            -- address the confirmation applies to
    confirm_hash     text,                     -- sha256 of the emailed token; NULL once used
    confirm_expires  timestamptz,
    confirmed_at     timestamptz,
    disabled_reason  text,                     -- 'bounced' | 'complaint' | NULL
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);
-- Row absent = feature off. Active = confirmed_at IS NOT NULL AND disabled_reason IS NULL
-- AND users.email = email (changing the address silently deactivates it).

CREATE TABLE email_digests (
    id           uuid PRIMARY KEY,
    user_id      uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    room_id      uuid REFERENCES rooms(id) ON DELETE CASCADE,   -- NULL for kind='confirm'
    kind         text NOT NULL CHECK (kind IN ('confirm','digest')),
    unread_count integer NOT NULL DEFAULT 0,
    provider_id  text,                         -- Postmark MessageID once accepted
    status       text NOT NULL DEFAULT 'sending'
                 CHECK (status IN ('sending','pending','delivered','bounced','unknown','failed')),
    detail       text,                         -- provider message, bounded
    sent_at      timestamptz NOT NULL DEFAULT now(),
    checked_at   timestamptz
);
CREATE INDEX email_digests_cooldown_idx ON email_digests (user_id, room_id, sent_at DESC);
CREATE INDEX email_digests_open_idx ON email_digests (sent_at) WHERE status IN ('sending','pending');
```

Down migration drops both tables. No destructive change to existing tables.

## Semantics

**At-most-once.** The `email_digests` row is inserted (`sending`) before the provider call. A crash between insert and send leaves a `sending` row that counts toward the cooldown, so a restart never double-sends. A `sending` row older than 10 min becomes `failed`.

**Candidate query** (one grouped scan over unread receipts of opted-in users, bounded):

```sql
SELECT s.user_id, ms.room_id, count(*) AS n, min(ms.created_at) AS oldest
FROM email_digest_settings s
JOIN users u ON u.id = s.user_id AND u.enabled AND u.email = s.email
JOIN message_receipts mr ON mr.user_id = s.user_id AND mr.read_at IS NULL
JOIN messages ms ON ms.id = mr.message_id AND ms.deleted_at IS NULL
                AND ms.author_id <> s.user_id
WHERE s.confirmed_at IS NOT NULL AND s.disabled_reason IS NULL
  AND ms.created_at <= now() - make_interval(mins => s.delay_minutes)
  AND ms.created_at >= greatest(s.confirmed_at, now() - interval '24 hours')
  AND (u.last_seen_at IS NULL OR u.last_seen_at < now() - interval '5 minutes')
GROUP BY s.user_id, ms.room_id;
```

- The 24 h floor and the `confirmed_at` floor stop the first run from mailing about old backlog.
- Per-message eligibility (mode, direct vs mentioned) is not expressible once grouped. The query therefore also returns per-message rows (`ms.id`, `ms.author_id`, mention flag via `EXISTS (SELECT 1 FROM message_mentions ...)`) and Go does the grouping after applying `wantsPush`; the count and senders in the email come only from eligible messages.
- `EXPLAIN ANALYZE` on prod data is a gate before shipping; the opted-in set is tiny so the user join drives the plan.

**Per-candidate filters in Go** (cheap, after SQL): `Notifier.Connected(user)` false; `wantsPush(mode, isDirect, mentioned)` per message; cooldown:

```
last := newest email_digests row for (user, room) with kind='digest'
send if last is nil
     OR last.sent_at < now() - 1h
     OR EXISTS receipt of this user in this room with read_at > last.sent_at
and at least one eligible message created_at > last.sent_at
```

**Verification pass** (same tick, after the send pass): rows `pending` with `sent_at < now() - 2 min` → `Mailer.Status(id)`:
- `MessageEvents` has `Delivered` → `delivered`.
- has `Bounced`, or `SubscriptionChanged` with `SuppressSending=True` → `bounced`; settings get `disabled_reason`, `confirmed_at = NULL`.
- neither and `sent_at < now() - 1h` → `unknown`.
- neither and younger → left `pending`, rechecked next tick (details lag; HTTP errors are logged and retried, never change status).
Poll budget: at most 50 rows per tick.

## Mail layer changes

```go
// service/signup_invites.go
type Mail struct{ To, Subject, Body string; Stream, Tag string; Metadata map[string]string }

// optional capability; only Postmark implements it
type TrackedMailer interface {
    Mailer
    SendTracked(ctx context.Context, m Mail) (providerID string, err error)
    Status(ctx context.Context, providerID string) (MailStatus, error)
}
type MailStatus struct{ Delivered, Bounced, Suppressed bool; Detail string }
```

- `Postmark.Send` becomes a wrapper around `SendTracked`. `SendTracked` honours `Mail.Stream` over the configured stream, sends `Tag` and `Metadata` (`digest_id`), `TrackOpens=false`, `TrackLinks="None"`, and parses `MessageID` and `ErrorCode` from the 200 body (non-zero `ErrorCode` is an error).
- `Status` calls `GET /messages/outbound/{id}/details` with `X-Postmark-Server-Token`.
- The other six providers are untouched (they ignore the new `Mail` fields).
- `MailSettings` gains `Active(ctx) (providerID string, Mailer, bool)`. The worker proceeds only if the provider is `postmark` and the mailer satisfies `TrackedMailer`; otherwise the feature reports "unavailable" and nothing is sent.
- Constant `digestStream = "chat-digests"`. Admin prerequisite: that stream exists in Postmark and the sender signature is confirmed. Failure surfaces as a send error (HTTP 422), logged and recorded as `failed`.

## Worker — new package `internal/digest`

```go
type Worker struct {
    Store    *store.Store
    Notifier service.Notifier // Connected
    Mail     *service.MailSettings
    Origin   string           // links; empty = worker refuses to start (logged)
    Log      *slog.Logger
    Interval time.Duration    // 60 s
}
func (w *Worker) Run(ctx context.Context) // ticker: sendPass then verifyPass
```

Started next to `go bridge.Run(ctx)` in `internal/cli`. Single instance by design; ponytail: multi-instance would need an advisory lock around the tick.

## Email content (plain text)

Digest subject: `Unread in <room>` (DMs: `Unread from <name>`). Body: "N unread messages from A, B in <room>. Open: <ORIGIN>/rooms/<id>. Email notifications: <ORIGIN>/settings/notifications (turn off there)." No message text, no snippets. Every email carries `List-Unsubscribe` header pointing at the settings URL.

Confirmation: subject `Confirm email notifications`, body with `<ORIGIN>/confirm-email#token=<token>`. Token: `id.NewToken()`, stored hashed, valid 24 h; fragment-carried like signup invites.

## API (OpenAPI first; contract check must stay green)

| Route | Auth | Behaviour |
|---|---|---|
| `GET /users/me/email-digest` | session | `{ delay_minutes \| null, email, confirmed, disabled_reason, available }` (`available` = Postmark active and `ORIGIN` set) |
| `PUT /users/me/email-digest` | session | body `{ delay_minutes }` (null = off → deletes row). Requires user email. Creates or updates the row; a new or changed delay on an unconfirmed row sends the confirmation mail. 409 if user has no email; 503 if unavailable. Rate-limited (reuse the existing limiter): 3 confirmation mails per hour per user. |
| `POST /email-digest/confirm` | none (token) | body `{ token }`; sets `confirmed_at`, clears `confirm_hash`. 404 on unknown/expired token. |

The web UI and Android settings call these; the UI reads `disabled_reason` to show "emails to X bounced". Contract changes land server-side first, then `openapi.yaml` is copied to the web UI (see CLAUDE.md Deploy).

## Admin alerts on delivery problems

Requirement: every outcome other than delivered reaches the admins as a chat message. Applies to digests and confirmation mail. Postmark reference: Context7 `/websites/postmarkapp_developer` (send API error codes, bounce types, message events).

**What alerts** (everything except `Delivered`):

| Source | Condition | Class |
|---|---|---|
| Send call | HTTP 422 `ErrorCode` 406 (inactive recipient), 300 (invalid address) | recipient |
| Send call | `ErrorCode` 10 (bad token), 1235 (stream missing), 1236, 412/413 (account not approved), 1480 (IP not allowed), 422 (invalid server), network or 5xx | config |
| Details poll | `Bounced` event (any type: HardBounce, SoftBounce, Blocked, DMARCPolicy, SpamNotification, ...) | recipient |
| Details poll | `SubscriptionChanged` with `SuppressSending=True` (spam complaint, manual suppression) | recipient |
| Details poll | `Transient` event with no `Delivered` by the 1 h deadline | recipient |
| Worker | row reaches `unknown` (no terminal event after 1 h) or `failed` (stuck `sending`) | recipient |

A `Transient` that later resolves to `Delivered` never alerts.

**Channel.** A system bot DMs every enabled admin, plus an `audit_log` row per event. Precedent: inbound webhooks (`WebhookService.Create`) already create a `role='bot'` user with `password_hash='!'` and a bot-to-user DM. The mail-alert bot is created lazily by the worker (username `bot-mail-alerts`, display name "Mail alerts"), and one DM per admin is created lazily. Alerts are posted through the normal message path, so WS and push apply. The DM privacy gate (`AllowPrivateMessages`) is bypassed: this is an operator message, like `Self` in the webhook CLI. Admins with notification mode `never` still receive it in the room list but no push.

**Throttle.**
- `recipient` class: one alert per event (one per failed digest).
- `config` class: one alert per hour per distinct cause (`ErrorCode` or error kind), body carries the count since the last alert.
- Audit rows are written for every event regardless of throttle.
- State: new table `mail_alert_state (cause text PRIMARY KEY, last_alert_at timestamptz, suppressed_count int)`, part of migration 011.

**Content** (plain text; the agreed choice is username plus email address):

```
Email problem: bounced
User: alice (alice@example.com)
Room: <room name>        (omitted for confirmation mail)
Detail: smtp;550 5.1.1 mailbox does not exist
Action: email notifications turned off for this user.
```
Config class: `Email problem: Postmark rejected sends (ErrorCode 1235: stream does not exist) — 14 failures in the last hour. Check Admin → Mail settings.`
Provider text is truncated to 300 chars. Note: the address lands in chat history; push payloads stay identifier-only, so it is not in the push body.

**Admins.** `users.role = 'admin' AND enabled`. With none enabled the alert is audit-only and logged at warn.

**Failure of the alert itself.** Alert posting never blocks the worker; an error is logged and the audit row is still written. Because chat is independent of Postmark, alerts survive a total Postmark outage.

New code: `digest.Alerter` (`Notify(ctx, Problem)`), used by the send and verify passes. Inserts through the existing message-creation service (`MessageService.Create`) as the bot principal; no new send path.

## Security

- Opt-in only; confirmation proves control of the address. Changing `users.email` deactivates the digest until reconfirmed (comparison in the candidate query).
- Tokens hashed at rest, single use, 24 h expiry; confirm endpoint rate-limited.
- No chat text leaves the server. Room and sender names do (display names), which is why confirmation exists.
- Postmark token stays in sealed mail settings; never logged. Provider error bodies are bounded (existing `call` caps at 2 KiB) and stored truncated in `detail`.
- Authorization tests: a user can only read/change their own setting; confirm token for user A cannot activate B.

## Tests (go test, integration DB + fake Postmark server)

1. Candidate selection: delay not elapsed, elapsed, author's own message, deleted message, backlog older than 24 h and older than `confirmed_at` — each excluded/included correctly.
2. Policy: modes all/mentions/directs/never, DM vs group, mention via `message_mentions`, per-room override.
3. Suppression: connected user; `last_seen_at` within 5 min; offline past 5 min.
4. Cooldown: second digest blocked within 1 h; allowed after a read; allowed after 1 h; restart (new worker, same DB) does not resend.
5. Unconfirmed, bounced, email-changed, user disabled: never sends.
6. Provider gating: non-Postmark active provider → no send, `available=false`.
7. Verification: fake details endpoint returns Delivered / Bounced / Suppressed / nothing; statuses and the bounce → setting-off transition; stuck → `unknown` after 1 h; HTTP error leaves `pending`.
8. Postmark `SendTracked`: `MessageStream` override, `Tag`, `Metadata`, tracking off, `ErrorCode != 0` is an error, `MessageID` returned.
10. Alerts: each non-delivered path (406, 300, config codes, Bounced, suppression, Transient-unresolved, unknown, failed) posts one DM to each enabled admin and writes an audit row; Delivered and Transient-then-Delivered post nothing; config-class repeats collapse to one per hour with a count; no admins = audit only; DM bypasses `AllowPrivateMessages`; bot account cannot log in; a failing alert post does not stop the worker; message body contains username and address, never the token.
9. API: authz, 409 no email, 503 unavailable, confirm token happy/expired/reused/cross-user; rate limit.

## Staging (for `/sc:implement`, each stage compiles and passes tests)

1. Mail layer: `Mail` fields, `TrackedMailer`, Postmark `SendTracked`/`Status`, `MailSettings.Active`. Tests 8.
2. Migration 011, store methods (settings CRUD, candidate query, digest rows). Tests 1, 5 at store level.
3. Worker send pass + policy + cooldown + suppression. Tests 1–4.
4. Verification pass + bounce handling. Test 7.
4b. Admin alerts: `mail_alert_state` table, bot + DM bootstrap, `Alerter`, throttle, audit rows. Tests 10.
5. API + OpenAPI + confirm flow + rate limit. Tests 9. Contract check.
6. Web + Android settings UI (separate repos, after server deploy).
7. Prod gate: `ORIGIN` set on v1 (not found in `.env`/compose when checked), `chat-digests` stream and sender signature in Postmark, `EXPLAIN ANALYZE` of the candidate query.

## Risks

- `ORIGIN` unset on prod → worker refuses to start and the API reports `available=false`.
- Postmark details lag: handled by the 2 min wait and `pending` recheck; worst case `unknown`.
- Receipts are seeded only for messages sent after receipts existed; RC-imported history has none, so it cannot trigger mail (the 24 h floor also covers it).
- The unread definition includes archived or muted rooms; per-room `never` mode excludes them via policy.
