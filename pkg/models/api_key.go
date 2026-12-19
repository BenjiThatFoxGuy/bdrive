package models

import "time"

type APIKey struct {
	ID                string     `gorm:"type:text;primaryKey"`
	UserId            int64      `gorm:"type:bigint;not null;index:api_keys_user_created_idx,priority:1"`
	Name              string     `gorm:"type:text;not null"`
	TokenHash         string     `gorm:"type:text;not null;uniqueIndex"`
	SessionHash       string     `gorm:"type:text;not null;index"`
	CreatedAt         time.Time  `gorm:"not null;default:timezone('utc'::text, now());index:api_keys_user_created_idx,priority:2,sort:desc"`
	LastUsedAt        *time.Time `gorm:"index"`
	LastUsedIP        *string    `gorm:"type:text"`
	LastUsedUserAgent *string    `gorm:"type:text"`
}

func (APIKey) TableName() string {
	return "teldrive.api_keys"
}
