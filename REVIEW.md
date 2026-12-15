# REVIEW — incomplete logic, notifications, read state

Scope: `gochatserver`, `gochatwebui`, `gochatandroid`. Static analysis via CodeGraph plus targeted reads. Nothing was run, so every runtime claim is inferred from code. Confidence: **high** = read the code path end to end; **moderate** = one link in the chain inferred; **low** = suspicion.

Known issues examined: (A) notifications not working, (B) messages still show unread in the room list after viewing.

---

## A. Notifications not working

Push path: `MessageService.Send` → `Sender.NotifyMessage` (`internal/push/sender.go:97`) → per-member policy → web-push to registered UnifiedPush/Web endpoints → client fetches message over REST and shows it.

### A1. Default mode `mentions` never pushes DMs (high)
`notification_preferences` has no default row at user creation (nothing in `InsertUser`/signup/rcmigrate inserts one). `NotifyMessage` falls back to `"mentions"` (`sender.go:118`). The policy is:

```
wants = all || (directs && isDirect) || (mentions && mentionSet[uid])
```

A plain DM from user B to user A, with A on the default, is neither `directs` nor a mention, so **no push**. Only an explicit `@username` pushes. This alone explains "notifications not working" for most users. The comment at `sender.go:118` says "store default row is written at user creation"; that is false.

### A2. No UI to change notification mode (high web, moderate Android)
The server exposes `GET/POST /users/me/notifications`. `gochatwebui/src` has zero calls to it (only `schema.d.ts`). Android has `HubClient` wrappers (`HubClient.kt:188,191`) and I found no screen using them. Users cannot escape A1.

### A3. Push suppressed while the user is "subscribed" to the room (high server logic, moderate impact)
`sender.ActiveIn = hub.SubscribedToRoom` (`app.go:76`). Subscription = "WS connection has sent `subscribe` for this room", with no foreground/visibility notion.
- **Android**: `ChatScreen.kt:66` subscribes; nothing in `app/` ever calls `unsubscribe`. While the process holds the WS, every room opened since connect stays subscribed, backgrounded or not, so no push for it. `HubSocket` also re-sends the `subscribed` set on reconnect.
- **Web**: `unsubscribeAll` runs only when switching rooms or dropping one (`rooms.ts:108,353`). Last-opened room stays subscribed after the tab is hidden or the user navigates to Contacts/Settings.

### A4. Web: hidden tab on the open room is silent (high)
`rooms.ts:453-457`: if `conversationOpen === roomId`, it sends `ws.read` and sets `unread=0` and skips the desktop `Notification` branch even when `document.hidden`. Combined with A3 (server skips push) and the service worker (skips when any window is visible, `sw.ts`; a hidden window isn't "visible", but no push is ever sent), the message is auto-read with **no alert at all**.

### A5. Android failures are swallowed silently (moderate)
`Push.kt`: `register` returns silently with no distributor or with several non-ntfy distributors; `onEndpoint`, `validate`, `notify`, `reRegister` all `catch (_: Exception)` with no log or UI state. A failed device registration or validation leaves the user with no push and no signal. `docs/IMPLEMENTATION.md:91` confirms on-device testing was never done. Also: no notification cancel when the room is read elsewhere; notification id = `roomId.hashCode()` collapses all messages of a room into one (fine, but body is only the latest).

### A6. Web push edge (moderate)
`pushActive()` is `localStorage.getItem("pushDeviceId")`. If the server revoked the endpoint (404/410 → `RevokePushEndpointByID`) the key stays, so the in-page `Notification` fallback stays disabled forever while push is dead. No re-validation on app start.

### A7. Server (low)
- `NotifyMessage` returns silently when `keyPair == nil` and logs only at debug for "no targets". Production visibility into why a push didn't go is poor: add an info-level counter/reason (mode skip, active skip, no endpoint).
- `SubscribedToRoom` is per-process (documented, `IMPLEMENTATION.md:81`); fine single-instance.

---

## B. Read state: viewed rooms still show unread in the room list

Server unread = `count(message_receipts WHERE user_id=me AND read_at IS NULL)` per room (`store/rooms.go:150-155`). Server side `RoomService.Read` is correct in outline: `MarkRead` + `StampReceiptsRead` up to the message time.

### B1. Web uses a fire-and-forget WS frame and zeroes the count locally anyway (high mechanism, moderate that it's *the* cause)
`loadMessages` (`rooms.ts:177-182`) does `ws.read(roomId, newestId); conv.unread = 0`. `WSClient.sendFrame` silently drops when `readyState !== OPEN` (`ws/client.ts:115`). On page load/reload/reconnect the room view mounts before the socket opens, so the read frame is lost while the UI says 0. The next `loadRooms()` (reconnect `resync()`, reload) restores the server's non-zero count. Server `error` envelopes ("read failed") are also not surfaced. The same pattern is at `rooms.ts:456`.
Fix direction: use the already-existing REST `POST /rooms/{id}/read` (awaited, as `markRead` does) or queue frames until open; only zero locally on success.

### B2. Opening ≠ reading (moderate)
`loadMessages` marks the newest message read the moment a room is opened, even if the window is hidden or unfocused, and `message.created` for the open room does the same (A4). This over-reads (lost unread signal) and contributes to A4.

### B3. Multi-device: web ignores `room.read_state_changed` (high)
`rooms.ts:529-531` is a no-op. The server broadcasts that event with `ToRoom`, i.e. to **every member of the room**, including other users, and the payload carries `user_id`. Web needs to apply it only when `user_id === me` (clears unread on my other devices); Android handlers should be checked for the same filter (`CometChatConversationsViewModel.kt:524` refreshes on any such event).

### B4. Server minor (moderate)
- `MarkRead` sets `read_at = now()` without `COALESCE` (`store/messages.go:95`): re-reading rewrites the original read time shown as a receipt.
- `MarkRead` and `StampReceiptsRead` are separate statements, not one transaction; a failure between leaves the cursor advanced but older rows unread.
- Sidebar nav badge: `NavLink` supports `notifications` but `Navigation.vue` never passes it, so no aggregate unread on the Conversations icon.

### B5. Classic layout (low)
`Conversation.vue:141-146` `handleRemoveUnread` zeroes the count locally on click, independent of the server call. If the room view then fails to mark read (B1), the badge vanishes and reappears on next sync.

---

## C. Other incomplete logic found

Web (`gochatwebui`):
- Stage stubs: `room.pinned_changed` handler is a no-op (`rooms.ts:525`), reactions rely on payload only, "sidebar notifications stage 4" (`rooms.ts:596`), attachments mock in `store/defaults.ts`, stale "stage 3/4" comments in `store.ts`, `mappers.ts`.
- `message.created` for a room not in the list only shows a generic toast, no unread increment, no room reload (`rooms.ts:442-449`).

Server (`docs/IMPLEMENTATION.md` unchecked): image metadata extraction, attachment janitor, LISTEN/NOTIFY multi-instance, Android on-device test, self-service webhooks, RC bridge gaps (streams, attachments, reactions, unread sync), rate-limit tests, idempotency keys. The doc also still says passkey web UI / Android are "pending" while the web has `PasskeySettings.vue`; the doc is stale.

Android (`gochatandroid`): no notification-mode UI (A2); no unsubscribe lifecycle (A3); no foreground/background WS handling found (`ProcessLifecycle` not used); silent-failure push (A5).

## C2. Android deep pass (`gochatandroid`)

- **~~No REST resync after a WS drop~~ — retracted.** `HubSocket.onReconnected` is unused, but the view models resync through `HubBridge.connection` on every `Connected` state (Conversations → `refreshList`, MessageList → `fetchMissedMessages`). My first pass missed this; it was wrong.
- **Stale-token reconnect loop (moderate):** `onFailure` always reschedules with capped 60 s backoff, forever, using the stored bearer token; a revoked session (401 on upgrade) is not recognised, since `onUnauthorized` fires only for REST calls (`HubClient.kt:117`).
- **No lifecycle handling (moderate):** the socket is opened at login and never closed or downgraded on background/foreground; combined with A3 this keeps rooms "subscribed" and suppresses push while the app sits in the background.
- **Read path (moderate):** `MessageListDataSourceImpl.markAsRead` calls REST then a WS frame: fine, but the UI-kit view model calls it on list display, with no foreground/visibility check, so an open-but-backgrounded chat marks messages read (same over-read as B2). `markAsUnread` is `unsupported`.
- **Push (moderate):** one notification per room (id = `roomId.hashCode()`), never cancelled when the room is read on another device; `room_id` intent is handled (`onNewIntent`, `singleTop`) correctly.
- **Notification mode (high):** wrappers exist, no screen (A2).

## D. Not reviewed
Auth/security paths, attachments/S3, RC bridge internals, CLI, mail, passkeys, Android UI kit beyond the hub layer. Say the word for a security or architecture pass.

---

## Suggested fix order
1. A1 + A2: DM pushes under default mode, plus a notification-mode setting in both clients.
2. B1: REST (or queued) mark-read on web; zero count on success only.
3. A3/A4: unsubscribe on background/hide (both clients) and let the server treat "subscribed" as "viewing"; notify when the tab is hidden.
4. B3: handle `room.read_state_changed` for `user_id === me` on web.
5. A5/A6: log + surface push registration failures; re-validate `pushDeviceId` at start.
6. B4: `COALESCE(read_at, now())`, single transaction.

Android additions (not started, per scope choice): assign `onReconnected` to a REST resync; stop reconnecting on 401; unsubscribe on background; notification-mode screen.

## Status (this session)
- Done, server: A1 (`wantsPush`, `internal/push/policy_test.go`), B4 (`COALESCE(read_at, now())`, `Rooms.Read` in one tx). `go test ./...` with `TEST_DATABASE_URL` passes.
- Done, web (`src/store/rooms.ts`, uncommitted, `vue-tsc`/eslint/prettier clean, no test added, store has no harness): B1 (awaited REST `readUpTo`, badge cleared only on success), B2/A4 (hidden tab neither marks read nor swallows the desktop notification; reads on return), B3 (own `room.read_state_changed` clears badge), A3-web (hidden tab with push registered unsubscribes; resync on return).
- Pending, web: notification-mode settings UI (A2), nav badge, A6.
- Done, web: notification-mode default picker (Settings → Notifications).
- Done, Android (compiles, core unit tests pass, not run on a device): stop reconnecting on 401 and fire `onUnauthorized`; `ChatScreen` unsubscribes on dispose; `MainActivity` closes the socket in `onStop` when push is registered and reconnects in `onStart` (the reconnect triggers the existing REST resyncs).
- Done, Android (compiles, core tests pass; `:app` unit tests can't resolve deps offline; not run on a device): push failures now logged (`GoChatPush` tag) and Settings shows whether push is registered; notification-mode labels reworded ("DMs + @mentions"); backgrounded chats no longer mark read (`Hub.appForeground`), and `onStart` marks the open room read on return.
- Correction: Android already had a notification-mode screen (`SettingsScreen.kt`); the earlier "no screen" finding (A2) was wrong for Android, right for web.
- Still unverified: on-device push (ntfy distributor), `docs/IMPLEMENTATION.md:91`.
- Nothing committed or deployed. Deploy order: server first, then webui build.

Per project rules, each fix starts with a failing test that reproduces it.
