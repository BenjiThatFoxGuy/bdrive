-- +goose Up
CREATE TABLE IF NOT EXISTS teldrive.api_keys (
    id text PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES teldrive.users(user_id) ON DELETE CASCADE,
    name text NOT NULL,
    token_hash text NOT NULL UNIQUE,
    session_hash text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT timezone('utc'::text, now()),
    last_used_at timestamptz,
    last_used_ip text,
    last_used_user_agent text
);

CREATE INDEX IF NOT EXISTS api_keys_user_created_idx
    ON teldrive.api_keys (user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS api_keys_session_hash_idx
    ON teldrive.api_keys (session_hash);

-- +goose Down
DROP TABLE IF EXISTS teldrive.api_keys;
