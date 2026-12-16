-- +goose Up
-- Email digests for unread messages (docs/EMAIL_DIGEST_DESIGN.md).
-- No row in email_digest_settings = feature off for that user.
CREATE TABLE email_digest_settings (
    user_id         uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    delay_minutes   smallint NOT NULL CHECK (delay_minutes IN (5, 15, 30, 60)),
    email           text NOT NULL,
    confirm_hash    text,
    confirm_expires timestamptz,
    confirmed_at    timestamptz,
    disabled_reason text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE email_digests (
    id           uuid PRIMARY KEY,
    user_id      uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    room_id      uuid REFERENCES rooms(id) ON DELETE CASCADE,
    kind         text NOT NULL CHECK (kind IN ('confirm', 'digest')),
    unread_count integer NOT NULL DEFAULT 0,
    provider_id  text,
    status       text NOT NULL DEFAULT 'sending'
                 CHECK (status IN ('sending', 'pending', 'delivered', 'bounced', 'unknown', 'failed')),
    detail       text,
    sent_at      timestamptz NOT NULL DEFAULT now(),
    checked_at   timestamptz
);
CREATE INDEX email_digests_cooldown_idx ON email_digests (user_id, room_id, sent_at DESC);
CREATE INDEX email_digests_open_idx ON email_digests (sent_at) WHERE status IN ('sending', 'pending');
CREATE UNIQUE INDEX email_digest_settings_confirm_idx ON email_digest_settings (confirm_hash) WHERE confirm_hash IS NOT NULL;

-- throttle for config-class mail failures: one admin alert per cause per hour
CREATE TABLE mail_alert_state (
    cause            text PRIMARY KEY,
    last_alert_at    timestamptz NOT NULL,
    suppressed_count integer NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE mail_alert_state;
DROP INDEX email_digest_settings_confirm_idx;
DROP INDEX email_digests_open_idx;
DROP INDEX email_digests_cooldown_idx;
DROP TABLE email_digests;
DROP TABLE email_digest_settings;
