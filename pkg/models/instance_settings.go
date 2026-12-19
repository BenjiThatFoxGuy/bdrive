package models

import (
	"encoding/json"
	"time"

	"gorm.io/datatypes"
)

type InstanceSettings struct {
	Key       string         `gorm:"type:text;primaryKey"`
	Value     datatypes.JSON `gorm:"type:jsonb;not null;default:'{}'"`
	UpdatedAt time.Time      `gorm:"default:timezone('utc'::text, now())"`
}

func (InstanceSettings) TableName() string {
	return "teldrive.instance_settings"
}

// ThumbnailConfig is the JSON structure stored under the "thumbnail" key.
type ThumbnailConfig struct {
	ResizerHost    string `json:"resizerHost"`
	ResizerWidth   int    `json:"resizerWidth"`
	ResizerQuality int    `json:"resizerQuality"`
}

type TelegramAccountMode string

const (
	TelegramAccountBotsOnly   TelegramAccountMode = "bots-only"
	TelegramAccountPreferUser TelegramAccountMode = "prefer-user"
	TelegramAccountUserOnly   TelegramAccountMode = "user-only"
)

// TelegramAccountConfig controls which account authenticates Telegram I/O.
// Both modes default to bots-only when no instance setting has been saved.
type TelegramAccountConfig struct {
	WriteMode TelegramAccountMode `json:"writeMode"`
	ReadMode  TelegramAccountMode `json:"readMode"`
}

// UnmarshalJSON preserves the old boolean settings during rollout.
func (c *TelegramAccountConfig) UnmarshalJSON(data []byte) error {
	var raw struct {
		WriteMode         TelegramAccountMode `json:"writeMode"`
		ReadMode          TelegramAccountMode `json:"readMode"`
		UserAccountWrites bool                `json:"userAccountWrites"`
		UserAccountReads  bool                `json:"userAccountReads"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.WriteMode = raw.WriteMode
	c.ReadMode = raw.ReadMode
	if c.WriteMode == "" {
		if raw.UserAccountWrites {
			c.WriteMode = TelegramAccountUserOnly
		} else {
			c.WriteMode = TelegramAccountBotsOnly
		}
	}
	if c.ReadMode == "" {
		if raw.UserAccountReads {
			c.ReadMode = TelegramAccountUserOnly
		} else {
			c.ReadMode = TelegramAccountBotsOnly
		}
	}
	return nil
}

func (c *TelegramAccountConfig) Normalize() {
	if c.WriteMode == "" {
		c.WriteMode = TelegramAccountBotsOnly
	}
	if c.ReadMode == "" {
		c.ReadMode = TelegramAccountBotsOnly
	}
}

func (c TelegramAccountConfig) Valid() bool {
	return validTelegramAccountMode(c.WriteMode) && validTelegramAccountMode(c.ReadMode)
}

func validTelegramAccountMode(mode TelegramAccountMode) bool {
	return mode == TelegramAccountBotsOnly || mode == TelegramAccountPreferUser || mode == TelegramAccountUserOnly
}
