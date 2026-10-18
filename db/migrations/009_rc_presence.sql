-- +goose Up
-- rcbridge presence (status indicator): stub rows carry the workspace user id
-- so the bridge can poll users.presence and fan status onto shared rooms.
ALTER TABLE users ADD COLUMN IF NOT EXISTS source_uid text;

CREATE INDEX IF NOT EXISTS users_source_uid_idx ON users (source_uid)
	WHERE source_uid IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS users_source_uid_idx;
ALTER TABLE users DROP COLUMN IF EXISTS source_uid;