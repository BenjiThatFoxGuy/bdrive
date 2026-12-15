package models

import (
	"testing"
)

func TestValidateStreamAllowsPlainPendingUpload(t *testing.T) {
	size := int64(11)
	state := "accepted"
	file := &File{Size: &size, UploadState: &state}
	if err := file.ValidateStream(); err != nil {
		t.Fatalf("plain pending upload should be streamable from staging: %v", err)
	}
}

func TestValidateStreamRejectsEncryptedPendingUpload(t *testing.T) {
	size := int64(11)
	state := "accepted"
	encrypted := true
	file := &File{Size: &size, UploadState: &state, Encrypted: &encrypted}
	if err := file.ValidateStream(); err == nil {
		t.Fatal("encrypted pending upload must not bypass Telegram payload validation")
	}
}
