-- +goose Up
-- file_metadata: extensible key-value metadata linked to files.
-- Current use: inline content for OS metadata files (._*, .DS_Store, etc.)
-- so they don't waste Telegram message slots.
-- Future: tags, labels, descriptions, search indexes.

CREATE TABLE IF NOT EXISTS teldrive.file_metadata (
    file_id    UUID        NOT NULL REFERENCES teldrive.files(id) ON DELETE CASCADE,
    key        TEXT        NOT NULL,
    value      BYTEA,                          -- binary data (inline file content)
    text_value TEXT,                            -- text data (future: tags, labels)
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (file_id, key)
);

CREATE INDEX idx_file_metadata_key ON teldrive.file_metadata(key);

COMMENT ON TABLE teldrive.file_metadata IS 'Extensible per-file metadata store; inline_content key holds OS junk file bytes';

-- +goose Down
DROP TABLE IF EXISTS teldrive.file_metadata;
