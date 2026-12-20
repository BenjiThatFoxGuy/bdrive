package models

import "time"

// FileMetadata is a generic key-value store linked to a file row.
// Keys are free-form strings; two value columns cover binary and text payloads.
//
// Current keys:
//
//	"inline_content" - blob_value holds the raw bytes of an OS metadata file
//	                   (.DS_Store, ._*, desktop.ini, Thumbs.db) that was stored
//	                   in the database instead of Telegram.
//
// Future keys: "tags", "label", "description", etc.
type FileMetadata struct {
	FileID    string    `gorm:"type:uuid;primaryKey"`
	Key       string    `gorm:"type:text;primaryKey"`
	Value     []byte    `gorm:"type:bytea;column:value"`
	TextValue *string   `gorm:"type:text;column:text_value"`
	CreatedAt time.Time `gorm:"autoCreateTime"`
}

func (FileMetadata) TableName() string { return "teldrive.file_metadata" }

// Well-known metadata keys.
const MetaKeyInlineContent = "inline_content"
