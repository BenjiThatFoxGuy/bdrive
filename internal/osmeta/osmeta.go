// Package osmeta parses and reconstructs OS-level metadata files
// (.DS_Store, ._* AppleDouble, desktop.ini) into canonical key-value metadata
// stored in the file_metadata table.
//
// Each OS file format is a serialization of the same underlying concepts
// (folder view preferences, file extended attributes, icons). This package
// normalises them into a format-neutral representation so that metadata
// uploaded from macOS could theoretically inform what another OS sees.
package osmeta

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/gwend/dsstore"
)

// --- Canonical metadata keys stored in file_metadata ---

// MetaKeyDSStore holds parsed .DS_Store records as JSON for a folder.
const MetaKeyDSStore = "dsstore_records"

// MetaKeyAppleDouble holds parsed AppleDouble entries as JSON for the target file.
const MetaKeyAppleDouble = "appledouble_entries"

// MetaKeyDesktopINI holds parsed desktop.ini sections as JSON for a folder.
const MetaKeyDesktopINI = "desktop_ini"

// --- .DS_Store ---

// DSStoreRecord is a JSON-friendly representation of one .DS_Store record.
type DSStoreRecord struct {
	FileName string `json:"filename"`
	Type     string `json:"type"`    // 4-char property code: "Iloc", "bwsp", "vstl", etc.
	Extra    uint32 `json:"extra"`   // unknown field preserved for round-trip
	DataLen  uint32 `json:"datalen"` // explicit data length for blob/ustr types
	Data     []byte `json:"data"`    // raw record data
}

// ParseDSStore parses .DS_Store binary content into canonical records.
func ParseDSStore(data []byte) ([]DSStoreRecord, error) {
	var store dsstore.Store
	if err := store.Read(bytes.NewReader(data)); err != nil {
		return nil, err
	}

	records := make([]DSStoreRecord, 0, len(store.Records))
	for _, r := range store.Records {
		records = append(records, DSStoreRecord{
			FileName: r.FileName,
			Type:     r.Type,
			Extra:    r.Extra,
			DataLen:  r.DataLen,
			Data:     r.Data,
		})
	}
	return records, nil
}

// ReconstructDSStore rebuilds a valid .DS_Store binary from canonical records.
func ReconstructDSStore(records []DSStoreRecord) ([]byte, error) {
	store := dsstore.Store{}
	for _, r := range records {
		store.Records = append(store.Records, dsstore.Record{
			FileName: r.FileName,
			Type:     r.Type,
			Extra:    r.Extra,
			DataLen:  r.DataLen,
			Data:     r.Data,
		})
	}

	var buf bytes.Buffer
	if err := store.Write(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// MarshalDSStoreRecords serializes records to JSON for storage.
func MarshalDSStoreRecords(records []DSStoreRecord) ([]byte, error) {
	return json.Marshal(records)
}

// UnmarshalDSStoreRecords deserializes records from JSON.
func UnmarshalDSStoreRecords(data []byte) ([]DSStoreRecord, error) {
	var records []DSStoreRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, err
	}
	return records, nil
}

// --- desktop.ini ---

// DesktopINI holds the parsed sections of a Windows desktop.ini file.
type DesktopINI struct {
	Sections map[string]map[string]string `json:"sections"`
}

// ParseDesktopINI parses a desktop.ini text file.
func ParseDesktopINI(data []byte) (*DesktopINI, error) {
	ini := &DesktopINI{Sections: make(map[string]map[string]string)}
	currentSection := ""

	for _, line := range strings.Split(DecodeText(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			currentSection = line[1 : len(line)-1]
			if ini.Sections[currentSection] == nil {
				ini.Sections[currentSection] = make(map[string]string)
			}
			continue
		}
		if idx := strings.IndexByte(line, '='); idx > 0 && currentSection != "" {
			key := strings.TrimSpace(line[:idx])
			value := strings.TrimSpace(line[idx+1:])
			ini.Sections[currentSection][key] = value
		}
	}
	return ini, nil
}

// ReconstructDesktopINI rebuilds a valid desktop.ini from canonical data.
func ReconstructDesktopINI(ini *DesktopINI) []byte {
	var buf bytes.Buffer
	for section, kvs := range ini.Sections {
		buf.WriteString("[" + section + "]\r\n")
		for k, v := range kvs {
			buf.WriteString(k + "=" + v + "\r\n")
		}
		buf.WriteString("\r\n")
	}
	return buf.Bytes()
}

// MarshalDesktopINI serializes to JSON for storage.
func MarshalDesktopINI(ini *DesktopINI) ([]byte, error) {
	return json.Marshal(ini)
}

// UnmarshalDesktopINI deserializes from JSON.
func UnmarshalDesktopINI(data []byte) (*DesktopINI, error) {
	var ini DesktopINI
	if err := json.Unmarshal(data, &ini); err != nil {
		return nil, err
	}
	return &ini, nil
}
