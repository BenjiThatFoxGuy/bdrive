package models

import (
	"encoding/json"
	"testing"
)

func TestTelegramAccountConfigDefaultsAndModes(t *testing.T) {
	config := TelegramAccountConfig{}
	config.Normalize()
	if config.ReadMode != TelegramAccountBotsOnly || config.WriteMode != TelegramAccountBotsOnly {
		t.Fatalf("default modes = read %q, write %q; want bots-only for both", config.ReadMode, config.WriteMode)
	}
	if !config.Valid() {
		t.Fatal("normalized defaults should be valid")
	}

	config = TelegramAccountConfig{ReadMode: TelegramAccountPreferUser, WriteMode: TelegramAccountUserOnly}
	if !config.Valid() {
		t.Fatal("independent valid modes should be accepted")
	}
}

func TestTelegramAccountConfigReadsLegacyBooleans(t *testing.T) {
	tests := []struct {
		name  string
		json  string
		read  TelegramAccountMode
		write TelegramAccountMode
	}{
		{"old both off", `{"userAccountReads":false,"userAccountWrites":false}`, TelegramAccountBotsOnly, TelegramAccountBotsOnly},
		{"old read on", `{"userAccountReads":true,"userAccountWrites":false}`, TelegramAccountUserOnly, TelegramAccountBotsOnly},
		{"old write on", `{"userAccountReads":false,"userAccountWrites":true}`, TelegramAccountBotsOnly, TelegramAccountUserOnly},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var config TelegramAccountConfig
			if err := json.Unmarshal([]byte(tt.json), &config); err != nil {
				t.Fatal(err)
			}
			if config.ReadMode != tt.read || config.WriteMode != tt.write {
				t.Fatalf("got read %q, write %q; want read %q, write %q", config.ReadMode, config.WriteMode, tt.read, tt.write)
			}
		})
	}
}
