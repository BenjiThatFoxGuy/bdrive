package osmeta

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// AppleDouble magic number and version.
const (
	appleDoubleMagic   uint32 = 0x00051607
	appleDoubleVersion uint32 = 0x00020000
)

// Well-known AppleDouble entry IDs.
const (
	EntryIDDataFork     = 1
	EntryIDResourceFork = 2
	EntryIDRealName     = 3
	EntryIDComment      = 4
	EntryIDIconBW       = 5
	EntryIDIconColor    = 6
	EntryIDFinderInfo   = 9
	EntryIDMacFileInfo  = 10
	EntryIDProDOSInfo   = 11
	EntryIDMSDOSInfo    = 12
	EntryIDShortName    = 13
	EntryIDAFPFileInfo  = 14
	EntryIDDirID        = 15
)

// AppleDoubleEntry represents one entry from an AppleDouble file.
type AppleDoubleEntry struct {
	ID   uint32 `json:"id"`
	Data []byte `json:"data"`
}

// AppleDouble holds the parsed content of a ._ sidecar file.
type AppleDouble struct {
	Filler  [16]byte           `json:"-"`
	Entries []AppleDoubleEntry `json:"entries"`
}

// ParseAppleDouble parses a ._ (AppleDouble) sidecar file.
func ParseAppleDouble(data []byte) (*AppleDouble, error) {
	if len(data) < 26 {
		return nil, errors.New("appledouble: too short")
	}

	r := bytes.NewReader(data)

	var magic, version uint32
	if err := binary.Read(r, binary.BigEndian, &magic); err != nil {
		return nil, err
	}
	if magic != appleDoubleMagic {
		return nil, fmt.Errorf("appledouble: bad magic 0x%08x", magic)
	}
	if err := binary.Read(r, binary.BigEndian, &version); err != nil {
		return nil, err
	}
	if version != appleDoubleVersion {
		return nil, fmt.Errorf("appledouble: unsupported version 0x%08x", version)
	}

	ad := &AppleDouble{}
	if _, err := io.ReadFull(r, ad.Filler[:]); err != nil {
		return nil, err
	}

	var numEntries uint16
	if err := binary.Read(r, binary.BigEndian, &numEntries); err != nil {
		return nil, err
	}

	type entryDescriptor struct {
		ID     uint32
		Offset uint32
		Length uint32
	}
	descriptors := make([]entryDescriptor, numEntries)
	for i := range descriptors {
		if err := binary.Read(r, binary.BigEndian, &descriptors[i].ID); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.BigEndian, &descriptors[i].Offset); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.BigEndian, &descriptors[i].Length); err != nil {
			return nil, err
		}
	}

	for _, d := range descriptors {
		if d.Length == 0 {
			ad.Entries = append(ad.Entries, AppleDoubleEntry{ID: d.ID, Data: []byte{}})
			continue
		}
		if int(d.Offset+d.Length) > len(data) {
			return nil, fmt.Errorf("appledouble: entry %d extends beyond file", d.ID)
		}
		entry := AppleDoubleEntry{
			ID:   d.ID,
			Data: make([]byte, d.Length),
		}
		copy(entry.Data, data[d.Offset:d.Offset+d.Length])
		ad.Entries = append(ad.Entries, entry)
	}

	return ad, nil
}

// ReconstructAppleDouble rebuilds a valid ._ file from parsed entries.
func ReconstructAppleDouble(ad *AppleDouble) ([]byte, error) {
	var buf bytes.Buffer

	if err := binary.Write(&buf, binary.BigEndian, appleDoubleMagic); err != nil {
		return nil, err
	}
	if err := binary.Write(&buf, binary.BigEndian, appleDoubleVersion); err != nil {
		return nil, err
	}
	if _, err := buf.Write(ad.Filler[:]); err != nil {
		return nil, err
	}
	if err := binary.Write(&buf, binary.BigEndian, uint16(len(ad.Entries))); err != nil {
		return nil, err
	}

	// Header size: 4 (magic) + 4 (version) + 16 (filler) + 2 (count) = 26
	// Each descriptor: 12 bytes
	headerSize := uint32(26 + 12*len(ad.Entries))

	// Calculate offsets.
	offset := headerSize
	type desc struct {
		id, off, length uint32
	}
	descs := make([]desc, len(ad.Entries))
	for i, e := range ad.Entries {
		descs[i] = desc{id: e.ID, off: offset, length: uint32(len(e.Data))}
		offset += uint32(len(e.Data))
	}

	// Write descriptors.
	for _, d := range descs {
		if err := binary.Write(&buf, binary.BigEndian, d.id); err != nil {
			return nil, err
		}
		if err := binary.Write(&buf, binary.BigEndian, d.off); err != nil {
			return nil, err
		}
		if err := binary.Write(&buf, binary.BigEndian, d.length); err != nil {
			return nil, err
		}
	}

	// Write entry data.
	for _, e := range ad.Entries {
		if _, err := buf.Write(e.Data); err != nil {
			return nil, err
		}
	}

	return buf.Bytes(), nil
}

// MarshalAppleDouble serializes to JSON for storage.
func MarshalAppleDouble(ad *AppleDouble) ([]byte, error) {
	return json.Marshal(ad)
}

// UnmarshalAppleDouble deserializes from JSON.
func UnmarshalAppleDouble(data []byte) (*AppleDouble, error) {
	var ad AppleDouble
	if err := json.Unmarshal(data, &ad); err != nil {
		return nil, err
	}
	return &ad, nil
}
