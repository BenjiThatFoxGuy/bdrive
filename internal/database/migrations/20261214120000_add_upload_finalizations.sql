-- +goose Up
-- +goose StatementBegin
ALTER TABLE teldrive.files ADD COLUMN IF NOT EXISTS upload_state text;

CREATE TABLE IF NOT EXISTS teldrive.upload_finalizations (
    user_id bigint NOT NULL,
    upload_id text NOT NULL,
    file_id uuid NOT NULL,
    status text NOT NULL,
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamp NOT NULL DEFAULT timezone('utc'::text, now()),
    last_error text NOT NULL DEFAULT '',
    created_at timestamp NOT NULL DEFAULT timezone('utc'::text, now()),
    updated_at timestamp NOT NULL DEFAULT timezone('utc'::text, now()),
    PRIMARY KEY (user_id, upload_id)
);

CREATE INDEX IF NOT EXISTS idx_upload_finalizations_ready
    ON teldrive.upload_finalizations (status, next_attempt_at, created_at);
CREATE INDEX IF NOT EXISTS idx_upload_finalizations_file_id
    ON teldrive.upload_finalizations (file_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS teldrive.idx_upload_finalizations_file_id;
DROP INDEX IF EXISTS teldrive.idx_upload_finalizations_ready;
DROP TABLE IF EXISTS teldrive.upload_finalizations;
ALTER TABLE teldrive.files DROP COLUMN IF EXISTS upload_state;
-- +goose StatementEnd
