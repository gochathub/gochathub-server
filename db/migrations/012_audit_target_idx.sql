-- +goose Up
CREATE INDEX audit_log_target_idx ON audit_log (target_id, created_at);

-- +goose Down
DROP INDEX audit_log_target_idx;
