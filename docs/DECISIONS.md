# Architectural Decisions

## ADR-001: Go application instead of PostgREST

Use Go for business logic.

Reason:

Chat requires authorization, WebSockets, notification orchestration, file handling, sessions, rate limiting, and client-specific realtime behavior. These are application concerns rather than simple database CRUD.

## ADR-002: PostgreSQL is the source of truth

All durable chat state lives in PostgreSQL.

## ADR-003: WebSocket + REST

REST is authoritative and integration-friendly.

WebSocket is a realtime optimization/transport.

Clients recover through REST after disconnects.

## ADR-004: ntfy via UnifiedPush

The existing ntfy infrastructure is used through UnifiedPush rather than creating a custom Android push system.

## ADR-005: No message broker

Do not add Redis/Kafka/RabbitMQ initially.

PostgreSQL transactions plus optional LISTEN/NOTIFY are sufficient for the intended architecture.

## ADR-006: Object storage for files

Do not put binary attachments in PostgreSQL.

## ADR-007: Separate clients

Web and Android are independent clients of the same backend.

## ADR-008: API-first

OpenAPI is a first-class contract because the server must integrate with existing custom applications.

## ADR-009: Per-message receipts

Add `message_receipts` (message_id, user_id, delivered_at, read_at) and report per-message sent/delivered/read state.

Reason: the web client (Avian fork) renders per-message delivery and read states in the message timeline. A room-level read cursor alone cannot produce them. Delivered is recorded on WebSocket delivery acknowledgement, read on read-cursor advancement. This supersedes the `DATABASE.md` guidance that avoided a separate receipt table; the Android client consumes the same states.

## ADR-010: Contacts table

Add a `contacts` table (owner_id, contact_user_id, unique pair) with add/remove/list operations and WebSocket sync events.

Reason: the web client is contact-centric — its compose modal and contact sidebar are driven by a friend list rather than room membership. Adding the entity server-side keeps the Android client's behavior consistent instead of diverging between platforms.

## ADR-011: Avatars via attachment upload with Gravatar fallback

Users and rooms carry an avatar uploaded through the attachment flow, referenced as `avatar_attachment_id`. The server resolves and exposes a `avatar_url` field in user/room payloads; when no upload exists and the user has an email, the URL falls back to Gravatar (derived server-side); with neither, clients render initials.

Reason: the web client renders avatars everywhere. Centralizing resolution server-side avoids leaking raw email addresses to other clients and keeps presigned-URL short-lived behavior consistent with attachments.

## ADR-012: Voice calls excluded from scope

No WebRTC signaling, call tables, or call endpoints. The Avian fork strips the call UI (dialer, call history, call modals).

Reason: calling is a large new subsystem absent from all requirements; if it ever becomes a requirement it will need its own ADR covering signaling transport and TURN/STUN.

## ADR-013: Privacy preferences as JSONB

Store the four client privacy toggles (`last_seen_visible`, `read_receipts`, `allow_group_invites`, `allow_private_messages`) in a JSONB `users.preferences` column, served by `GET/PATCH /users/me/preferences`.

Reason: the settings surface is small, low-stakes, and likely to grow; a JSONB column extends without migrations. Visibility of last-seen and read receipts is enforced server-side when generating payloads.

Defaults are functionality-on for the sharing toggles: unknown/missing keys
mean `allow_group_invites`, `allow_private_messages`, and (since 2026-10)
`last_seen_visible` are allowed; `read_receipts` stays opt-in/hidden. The
read-receipts preference also removes a user from sender-visible message
receipt aggregation (ADR-009) when set to false.

## ADR-014: Accounts are CLI-managed only

> Superseded in part by ADR-026: admins may now invite by email.

No self-registration, password reset, email verification, or SMTP integration. Users are created and password-reset through the admin CLI (`chat-server user create`, `chat-server user passwd`).

Reason: the deployment is self-hosted with no email infrastructure; account onboarding is an administrator action. The web fork strips the signup and password-reset pages. Revisit with an ADR if public sign-up is ever required.

## ADR-015: Web clients authenticate with an httpOnly session cookie

Browser clients authenticate via a server-side opaque session delivered as a `Set-Cookie` with the `__Host-` prefix, `Secure`, `SameSite=Lax`, `HttpOnly`. The same cookie authorizes the WebSocket upgrade, so credentials never appear in query parameters (`WEBSOCKETS.md`). Bearer API tokens remain the mechanism for Android, CLI, and integration clients.

All state-changing requests authenticated by the session cookie must pass a same-origin check (`Origin`/`Referer` match against the deployment origin) in addition to `SameSite=Lax`, to close the residual CSRF surface.

Login issues the token two ways by request: browser clients (default) get the
cookie only — the response body carries no token; clients that send
`token_request: true` (Android, integrations) receive the same opaque token in
the body for `Authorization: Bearer` use. One session, two transports.

Reason: httpOnly removes the token from XSS-read memory (the Avian template's `localStorage.token` pattern is dropped), and cookie-based browser sessions are the standard revocable mechanism for this API.

## ADR-016: Single origin, no CORS support

The deployment serves the web app and the API behind one origin through the reverse proxy. The API does not implement CORS.

Reason: CORS is deployment surface and attack surface for no requirement — Android and custom integrations do not care about CORS. A cross-origin web deployment can proxy instead. Revisit with a new ADR if a separate web origin is genuinely needed.

## ADR-017: Gravatar fallback parameters

When a user has no uploaded avatar and a stored email, `avatar_url` uses the Gravatar URL form `https://gravatar.com/avatar/<sha256(email)>?s=256&d=404` — SHA-256 of the lowercased trimmed email. The server does not proxy or HEAD-check; the client falls back to monogram rendering on a 404.

Reason: SHA-256 is Gravatar's current published hash; `d=404` lets clients detect absence without a placeholder identity; no server proxy avoids per-request latency and gravatar availability coupling.

Known trade-off: the email hash is exposed to any client that receives the payload, which permits offline correlation for known email addresses. Accepted for this deployment class (admin-provisioned accounts, no public sign-up).

## ADR-018: Hidden last-seen renders as null

When the target user's `last_seen_visible` preference disallows it, `last_seen_at` is serialized as JSON `null` rather than omitted.

Reason: `User` keeps a stable schema for generated clients (`last_seen_at` is a declared nullable field); omitting the field would make every client implementation handle absent-vs-null branching for no benefit.

## ADR-019: Rocket.Chat import — deterministic ids, sidecar schema, legacy bcrypt

`rcmigrate` imports a Rocket.Chat mongodump archive (`internal/migrate`, one-shot/delta). Choices:

- Deterministic UUIDv5 ids derived from source ids (fixed namespaces per kind) — re-runs upsert instead of duplicating; needed for repeatable cutover with fresh backups. No id-map table.
- Delta cursor in `app_config` (`migrate.rc`): message/avatar timestamps; only advances on runs that imported attachments (`--skip-files` sets `files_pending`).
- Legacy password hashes import as `bcrypt$` (bcrypt over SHA-256 hex, the Rocket.Chat/Meteor scheme); `pwd.Verify` accepts them and login re-hashes to argon2id. No plaintext is ever carried.
- 2FA enrollment (TOTP `secret`/`hashedBackup`, `email2fa`) is stored in a dedicated `migrate_rc_users` sidecar table — the 2FA feature does not exist yet, so no speculative schema; the future feature consumes this table at rollout. Resume tokens, cloud credentials and password history are not carried over.
- Archive parsing uses mongo-driver BSON decoding directly against the mongodump stream; no MongoDB instance is required at import time.

Reason: correctness of idempotent re-runs beats inventing a migration-tracking schema; keeping untouched auth material in a sidecar avoids both loss (2FA must re-enroll otherwise) and schema speculation. The sidecar rows are removed with the user (CASCADE) and the table can be dropped once 2FA consumes the data.

## ADR-020: Webhook messages are authored by a bot user; target is fixed per webhook

Inbound webhooks (`docs/WEBHOOKS.md`) post as a dedicated bot user per webhook (`users.role = 'bot'`, unusable password hash, login rejected, no sessions/tokens), and the webhook row binds exactly one room. A user target is a bot-to-user DM room created when the webhook is created. The payload never selects the recipient.

- `messages.author_id` is a user FK and membership is checked against the principal, so a real user row is required; impersonating the creating admin or a shared system user was rejected (provenance, per-webhook revocation).
- `role 'bot'` instead of an `is_bot` column: no change to `userCols`/Scan lists, and clients can badge on the existing `role` field.
- DM privacy: the target's `AllowPrivateMessages`/contact rules apply, except the CLI `--self` flag, which is an operator assertion that the target is the operator's own account (the CLI has no chat identity to verify). The check becomes real if webhook management is ever exposed over REST.
- Webhook text never resolves `@mentions` (`MessageInput.SkipMentions`, `json:"-"`), so inbound mail cannot ping users; normal push is unchanged.

Reason: a leaked secret can then only post into one room as an identifiable bot.

## ADR-021: Webhook secret in the URL path, hashed, with log redaction

`POST /hooks/{id}/{secret}`; secret from `id.NewToken()`, stored as `id.HashToken`, constant-time compare, optional CIDR allowlist, rotation via CLI with no overlap window. Postmark inbound has no signature and cannot set headers; the only options are credentials in the URL or an IP allowlist, and the path form serves both Postmark and the Worker with one scheme.

- Accepted weakness: the secret appears in the request line, so app logging (`withLogging`, `withRecover`) must redact it and the reverse proxy/CDN must mask `/hooks/` paths. A header secret is the upgrade for sources that can set one.
- All auth failures return the same 403 (it also stops Postmark retries).

## ADR-022: Webhook attachments are ingested server-side as bot-owned attachments

Email attachments arrive as base64 inside the JSON body and are stored through the existing attachment pipeline: `CreateUpload` (sanitizing, mime and size checks, server-generated key) then `Storage.PutObject` then `Complete`, all as the bot principal. `Storage` gains `PutObject` (already implemented on `S3`).

- A bad or oversize attachment becomes a line in the message body, never a failed request, so mail is not lost.
- Limits: 10 attachments per message (existing), `MAX_UPLOAD_BYTES` per file, `WEBHOOK_MAX_BODY_BYTES` per request, 2 concurrent ingests. Base64 JSON is held in memory about three times during decode; streaming decode is the upgrade path.
- Rejected alternatives: dropping attachments (user chose full fidelity) and a second bypass storage path (duplicates the validation).
- Message text is rendered inside a code fence with inline-code headers because `markdown.Validate` rejects raw HTML-like text (`<a@b.c>`) that every email contains.

## ADR-023: Rocket.Chat live bridge — per-user PAT delegation, mirror rooms, polling

`internal/rcbridge` continuously mirrors a running Rocket.Chat workspace into local rooms (docs/ROCKETCHAT-INTEGRATION.md was the requirements pass; research + open questions there). Choices:

- **Delegation, not bots**: each user pastes their own RC Personal Access Token (`users.generatePersonalAccessToken`, permission `create-personal-access-tokens`) + RC userId via `POST /api/v1/integrations/rocket-chat/link`. The PAT authenticates both REST and any future realtime socket (`login {resume: <PAT>}`); no RC-side admin, bot account, or federation. Federated routes (native Matrix federation = v7.11 Premium) were rejected as server-to-server scope beyond the goal.
- **Model A mirror** over fetch-through proxying: bridged rooms are real local rooms (`rooms.source = 'rocket_chat'`, `source_rid`, `source_synced_at` per-room watermark in 005). WS delivery, push, receipts, search, pagination need no special-casing; only posting routes remotely (`MessageService.Create` delegates to `App.RC.Send`).
- **Shared id space**: room/message/author uuidv5 ids come from the same namespaces as ADR-019 (`internal/rcids`), so linking a previously `rcmigrate`-imported workspace reopens identical rooms and `ON CONFLICT (id)` dedupes — no cutover migration.
- **RC identities**: remote authors become non-login stub users (`password_hash = '!'`, like webhook bots) unless the same `nsUser` id exists as an imported real user. The link owner's own RC account maps to their real local user. RC usernames colliding with local accounts get `-rc` suffixes.
- **Transport**: REST deltas only in v1 — `subscriptions.get?updatedSince` per link (watermark = max `_updatedAt` seen), `dm.history`/`groups.history` per dirty room, 100-message backfill on first sight, one 30 s poll goroutine for all links (sequential; shared rate-limit budget makes fan-out counterproductive). Endpoint-name renames (`im.*`→`dm.*`) handled by try-and-remember fallbacks. RC websocket streams are the known upgrade when push latency matters.
- **Send-through**: `chat.postMessage` with the user's PAT; local row is the RC echo's deterministic id, so the sync race with the echo dedupes by construction. Thread replies (`tmid`), edits/deletes back, reactions, attachments, `t=c` channels: out of scope v1, fail closed on the local side. (Channels: now mirrored, see ADR-028.)
- **Unlink** destroys the stored PAT (AES-256-GCM, key from `RC_PAT_KEY`, required whenever `RC_BASE_URL` is set); mirrored rooms remain as frozen local history.
- **Read state stays one-way**: reading on RC does not propagate; receipts are local-only. Limits mirror webhook conventions (never log the PAT, never echo it).

## ADR-024: Rocket.Chat bridge is per-user — own workspace URL, owner-keyed rows

Amends ADR-023 after a review found server-wide state where the data belongs to one user.

- **Per-user workspace**: `rocket_chat_links.base_url` (migration 006); `POST .../link` takes `base_url` (a deployment default `RC_BASE_URL` is optional). `RC_PAT_KEY` is now the feature switch. Every outbound call passes `push.CheckHost` (private-address rejection, `RC_ALLOW_HOSTS` allow-list, no redirects) because the URL is user input; endpoint-name caches are keyed per workspace.
- **Owner-keyed rows**: room/message/shadow-user ids = uuidv5(owner, workspace, remote id) (`rcbridge.rcID`). No row is shared between users — fixes the second user never joining a shared room, per-room watermarks shared across users, and one user's remote contacts leaking to others. Shadow accounts (`password_hash '!'`) are excluded from user search. Mirrored rooms refuse member adds/invites (they post through the owner's token; `Send` also requires `created_by = caller`).
- **Unlink hides**: `DeleteRCLink` destroys the PAT and archives the owner's mirrored rooms in one transaction; history is kept and a re-link restores the same rooms (deterministic ids).
- **Import continuity dropped**: live ids no longer share the `rcmigrate` namespaces, so an imported workspace is not adopted by the bridge (it would also pin the id to a single owner). Revisit with an explicit adopt step if needed.
- **Bugs fixed**: delta pulls re-fetched the full window (`source_synced_at` was never read back); DM history called `groups.history` (type compared as `"d"` against `"direct"`); `svc.RC` was a typed-nil interface when disabled.
- **Not done (ponytail)**: delete-my-mirror, per-user sync interval / type filters, per-workspace workers, HKDF per-user token keys.


## ADR-025: Passkeys (WebAuthn) as a passwordless login; Android via browser handoff

Design in `docs/PASSKEYS.md`.

- **Passwordless alternative, full MFA**: a discoverable passkey (resident key, user verification required) signs in alone and skips the TOTP challenge. Password (+TOTP) login is unchanged. Library: `go-webauthn/webauthn`; tests use `descope/virtualwebauthn`.
- **RP from `ORIGIN`**: RP ID = origin host, one allowed origin. `ORIGIN` unset → feature off (`404 passkeys_disabled`). Changing the host invalidates every registered passkey.
- **Storage**: `user_passkeys.credential` is the library's Credential as JSONB (sign count, flags, key stay library-owned); `credential_id` is lifted out for lookup. Ceremony state lives in `webauthn_ceremonies` (Postgres, single-use, 5 min), not process memory. User handle = the user's UUID bytes (no new `users` column).
- **Registration needs re-auth**: password, plus TOTP/backup code when 2FA is on, passed inline (same shape as `DisableTOTP`) — no "recently verified" server state. Sessions only; shadow accounts refused; max 10 passkeys. A clone warning (sign-count regression) fails the login and is audited.
- **Last-passkey guard**: deleting a user's last passkey is refused (409) when the account has no usable password. Dead code until passwordless accounts exist; kept on purpose.
- **Android = browser handoff, not Credential Manager**: Credential Manager needs `/.well-known/assetlinks.json` per server domain and per signing key (F-Droid/Play/debug differ). Instead the app opens a Custom Tab on the web login; after any login the page mints a 60 s one-time code bound to the app's PKCE challenge (`/auth/mobile/code`) and deep-links it; the app redeems it (`/auth/mobile/token`) for a normal API token. An intercepted deep link yields a code that is useless without the verifier.
- **Rate limits**: passkey `finish` and the code exchange share a dedicated per-IP bucket (`passkeyRate`, same ceiling as password login); `begin` only the global bucket.
- **Not done (ponytail)**: attestation / FIDO MDS (attestation `none`), related-origins, passkey-only enforcement, step-up on delete/rename.

## ADR-026: Email signup invites (supersedes ADR-014's "no email, CLI-only accounts")

Design in `docs/SIGNUP_INVITES_DESIGN.md`; requirements in `docs/SIGNUP_INVITES_REQUIREMENTS.md`.

- **Admin-initiated only**: an admin (REST, CLI `signup-invite`, webui Admin page) emails a one-time link; there is still no open registration, no password reset and no email verification beyond "you hold the link". CLI `user create` remains.
- **Token**: 256-bit, stored hashed (`signup_invites.token_hash`), single-use, 7-day expiry, revocable. The link carries it in the URL fragment (`ORIGIN/signup#token=…`) so it never reaches server logs or Referer; the API takes it in a POST body. Unknown/expired/used/revoked are indistinguishable (404).
- **Consume + create in one transaction**: a row-locking `UPDATE … WHERE unused` makes concurrent submits yield one account; validation failures roll back and leave the token live. Role is always `user`; the email comes from the invite row.
- **Resend = re-key**: one open invite per email (partial unique index); inviting an open email or `resend` rotates the token and resets expiry. `CreateUser` revokes an open invite for its email in the same transaction.
- **Email transport**: `service.Mailer` (real boundary, faked in tests). **Provider and credentials are admin-managed in the UI**, not env: Postmark, Amazon SES (aws-sdk-go-v2 sesv2, static IAM keys), Mailgun (US/EU), SendGrid, Resend, Brevo and generic SMTP, registry in `service.MailProviders` (the webui renders each provider's form from it) and senders in `internal/mail`. One saved config per provider plus an `active` pointer in `app_config` key `mail.settings`; switching keeps the other providers' credentials (`DELETE /admin/mail-settings/{provider}` wipes one). Secret fields (tokens, keys, SMTP password) are AES-GCM sealed with `SECRETS_KEY` (env; unset = nothing can be saved, feature off) and never returned (`has_secret` flags only). API providers have fixed hosts; only SMTP passes `push.CheckHost` per send (`MAIL_ALLOW_HOSTS` exempts self-hosted relays). No active provider = signup routes 404. Test send via `POST /admin/mail-settings/test`. The first cut's single `mail.smtp` value is read as the active `smtp` provider until the next save. `ORIGIN` must be set to build the link.
- **Abuse guard**: public routes share the per-IP login bucket; Turnstile (when configured) on `POST /signup`.
- **Password rule (signup only)**: 12–128 characters, no composition rules.
- **`users.username` uniqueness**: migration 008 adds the missing `UNIQUE` index (001 only had a CHECK, so the CLI's conflict path never fired). It fails if duplicates exist — resolve by hand.
- **Not done (ponytail)**: async mail queue (send is synchronous, 15 s bound), HTML mail, per-invite role/rooms, Postmark sender.

## ADR-027: Classic layout — per-user choice over an admin default

- **Preferences**: `layout` (`instance` | `modern` | `classic`, default `instance`) lives in the user's preferences JSONB; no migration. `instance_layout` is the admin default, filled on every GET/PATCH response and never stored, so a client resolves the layout from one fetch.
- **Admin default**: `GET|PUT /admin/ui-settings` (`default_layout`: modern | classic) in `app_config` key `ui.default_layout`; unset resolves to `modern`, so upgrading changes nothing. Admin only (403 otherwise).
- **No WS event**: a changed default applies on the user's next preferences load.
- **Room-list extras** (`GET /rooms` only, for the classic sidebar): `last_message` (newest non-deleted, body cut to 200 chars), `first_unread_message_id` (oldest unread for the caller; places the "unread messages" divider) and `peer_online` (direct rooms; true only when the peer is connected **and** has `last_seen_visible` on, so hidden/offline/unknown look the same). Computed with LATERAL joins in `ListRoomsForUser`; no schema change. Live presence changes still arrive as `presence.changed`.
- **Known gap**: the `presence.changed` broadcast does not check the peer's `last_seen_visible`; only the snapshot above does. Closing it needs the hub to know preferences.

## ADR-028: Rocket.Chat bridge mirrors channels; first sync reads `update`

Amends ADR-023 (channels out of scope) after production showed a linked account mirroring nothing.

- **Bug**: the first sync (no `updatedSince`) read only the `subscriptions` key. Current Rocket.Chat servers answer `{update, remove, success}` with or without `updatedSince`, so the first sync saw zero rooms, never set the watermark, and repeated forever. `listSubs` now merges `subscriptions` (legacy) and `update`. The test fixture emits the real shape.
- **Channels (`t=c`) are mirrored** as owner-only `private` local rooms, never `public`: a public local room would show up for other users, while the mirror is per owner (ADR-024). History comes from `channels.history`; direct rooms still use `dm.history` with the `im.history` fallback and private groups `groups.history`. `history` now takes the RC subscription type instead of the local room type, since `private` no longer identifies the endpoint.
- **Unchanged**: livechat (`t=l`) is ignored; thread replies, edits/deletes back, reactions and attachments stay out of scope (ADR-023).

## ADR-029: Email digests for unread messages (Postmark only)

Detail: `docs/EMAIL_DIGEST_DESIGN.md`. Extends ADR-026 (outbound mail) and keeps ADR-003 (push/email are delivery optimizations, PostgreSQL stays authoritative).

- **Opt-in, confirmed**: `PUT /users/me/email-digest` (delay 5/15/30/60 min, default off). Enabling emails a confirm link (`POST /email-digest/confirm`); digests start after the click. Changing `users.email` deactivates it until reconfirmed.
- **Trigger**: a message still unread (`message_receipts.read_at IS NULL`) after the delay, for users with no WS connection and not seen in 5 min, filtered by the push policy (`push.WantsPush`, incl. per-room overrides). One digest per user+room, 1 h cooldown, reset by a read. No message text is ever emailed. Messages older than 24 h or than the confirmation never qualify.
- **At-most-once**: the `email_digests` row is written before the provider call; a crash leaves a `sending` row that holds the cooldown and is failed after 10 min.
- **Postmark only**: the feature needs delivery verification, so it requires the active provider to implement `service.TrackedMailer` (`SendTracked` returns the Postmark `MessageID`, `Status` reads `GET /messages/outbound/{id}/details`). Stream `chat-digests`, tracking off. Verification is polling (no inbound webhook, no webhook credentials); delivered mails are re-checked for 7 days (30 min on day one, 6 h after) to catch a later spam complaint.
- **Bounce / suppression / rejected recipient** turn the setting off with a `disabled_reason`; the user sees it in settings.
- **Admin alerts**: every outcome other than delivered (send errors, any Bounced event, suppression, no verdict after 1 h, interrupted send) is written to `audit_log` and DMed to every enabled admin by the bot `bot-mail-alerts`. Config-class failures are throttled to one alert per cause per hour (`mail_alert_state`); the alert names the user and email address.
- **Where**: `service.DigestService` (settings API, worker, alerts), started from `serve`; single instance, no advisory lock (ponytail).

## ADR-030: Web admin user management

Detail: `docs/ADMIN_USERS_DESIGN.md`.

- **Access**: admin role AND browser session (`Principal.Kind == "session"`); API tokens get 403. Enforced by `adminOnly` middleware before any body is parsed, and again in `AdminUserService.Gate`.
- **Re-auth is stateless**: role change, password set, 2FA/passkey reset and delete carry the acting admin's `password` (+ `code` when the admin has 2FA) in the body (`AuthService.Reauth`). No session-level proof, no new endpoint. Failures are audited (`admin.reauth_failed`) and share the login rate bucket.
- **Guards**: self-disable/delete/demote and removing the last enabled admin → 409; the last-admin check row-locks enabled admins inside the tx. Shadow (`'!'`) accounts are invisible to every admin route; `bot` roles are not changeable.
- **CLI**: keeps its username-keyed `UserService` methods (recovery path, no actor, no re-auth); the web service is a sibling, not a wrapper. `user disable` and `user delete` share `removesAdmin` (last enabled admin → refused; create another admin first) and delete maps the history FK to a clear message. Everything else stays unrestricted.
- **Notices**: every action emails the affected user via the admin-configured mailer, best effort; mail off/no address/send failure never blocks the action (failure → `admin.notice_failed`). The set password is never mailed.
- **Out of scope**: direct create (use signup invites), emailed reset link, forced password change, admin edit of a user's digest delay/address (address needs the user's confirmation, ADR-029); admin can only turn a digest off.
- **Schema**: migration 012 adds `audit_log_target_idx` only.
- Hard delete only works for users with no history: `messages.author_id`, `message_revisions.editor_id`, `rooms.created_by` and `webhooks.bot_user_id` are `ON DELETE RESTRICT` by design. The admin route returns 409 (whole tx rolled back) and the admin disables instead. The CLI `user delete` gets the same refusal with a "disable instead" message; no tombstoning/anonymising in v1.
- Notice mail runs in a background goroutine (`AdminUserService.Wait` joins it in tests and in `serve` shutdown); a failure is logged and audited as `admin.notice_failed`. Setting the state a user is already in (enable an enabled user) is a no-op: no audit row, no mail.
- Re-auth throttle check + verify + failure record run under one process lock, so concurrent guesses cannot overshoot 5. The throttle also lets a thief with a stolen session lock the real admin out of destructive actions for 10 minutes; accepted.
- Admin-set passwords are 8-128 chars (signup invites: 12-128). Audit paging is keyset on (`created_at`, `id`): `before` + `before_id` / `next_before` + `next_before_id`.
- Re-auth runs after the cheap refusals (self-demote, short password) so a refused request never burns the admin's single-use TOTP step.
- Open WebSockets: disable, delete, and password/2FA/passkey reset call `Notifier.DropUser`, which cancels every live socket of the user. Limit: the CLI is a separate process with no hub, so CLI disable/delete still ends sockets only at reconnect.

## ADR-031: Audit messages and notifications

- **Messages**: `message.create`, `message.edit`, `message.delete` rows carry `room_id` and the body (edit: `old_body` + `body`; delete: `old_body`), written in the same transaction as the change. Admins can therefore read private messages, and text survives deletion, in `audit_log`.
- **Notifications**: one row per message per channel: `notification.websocket` (subscribed members), `notification.push` (per-member outcome, endpoint ids only), `notification.email` (per-member digest standing at send time).
- **Email sends**: `notification.email_sent` / `_failed` for every mail (digest, confirm, invite, admin notice); no bodies (they carry tokens). `notification.email_skipped` records a due digest held back, once per message, recipient and reason.
- **Not audited**: bodies backfilled or synced in from Rocket.Chat (notifications for them are), reactions.
- **Retention**: none; `audit_log` grows with traffic.

## ADR-032: Only the author edits a message

Room and server admins may delete a message but not rewrite it. Cross-server (Rocket.Chat) rooms refuse edit and delete: the change would stay local and diverge from the remote server.
