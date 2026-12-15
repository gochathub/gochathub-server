-- +goose Up
-- Room-list unread count and first-unread id read "my receipts with read_at IS NULL".
-- The existing partial index only covers delivered_at IS NULL; acked-but-unread rows
-- (the common case) had no index and forced scans as receipts grow.
CREATE INDEX message_receipts_unread_idx ON message_receipts (user_id) INCLUDE (message_id) WHERE read_at IS NULL;

-- +goose Down
DROP INDEX message_receipts_unread_idx;
