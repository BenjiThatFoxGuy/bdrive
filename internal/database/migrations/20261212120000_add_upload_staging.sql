-- +goose Up
-- +goose StatementBegin
-- Upload payloads are persisted in the local upload-staging cache before any
-- Telegram messages are created. This table makes the cache keys resumable
-- across API retries and process restarts.
CREATE TABLE IF NOT EXISTS teldrive.upload_staging (
    user_id bigint NOT NULL,
    upload_id text NOT NULL,
    part_no integer NOT NULL,
    stage_key text NOT NULL UNIQUE,
    name text NOT NULL,
    channel_id bigint NOT NULL DEFAULT 0,
    size bigint NOT NULL,
    encrypted boolean NOT NULL DEFAULT false,
    salt text NOT NULL DEFAULT '',
    block_hashes bytea,
    created_at timestamp NOT NULL DEFAULT timezone('utc'::text, now()),
    PRIMARY KEY (user_id, upload_id, part_no)
);

CREATE INDEX IF NOT EXISTS idx_upload_staging_created_at
    ON teldrive.upload_staging (created_at);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS teldrive.idx_upload_staging_created_at;
DROP TABLE IF EXISTS teldrive.upload_staging;
-- +goose StatementEnd
