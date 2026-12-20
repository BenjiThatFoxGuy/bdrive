package osmeta

import (
	"bytes"
	"testing"
)

func TestAppleDoubleRoundTrip(t *testing.T) {
	original := &AppleDouble{
		Entries: []AppleDoubleEntry{
			{ID: EntryIDFinderInfo, Data: make([]byte, 32)},          // 32 bytes of zeroed FinderInfo
			{ID: EntryIDResourceFork, Data: []byte("resource data")}, // some resource fork
		},
	}

	// Reconstruct binary
	bin, err := ReconstructAppleDouble(original)
	if err != nil {
		t.Fatal(err)
	}

	// Parse it back
	parsed, err := ParseAppleDouble(bin)
	if err != nil {
		t.Fatal(err)
	}

	if len(parsed.Entries) != len(original.Entries) {
		t.Fatalf("entry count: got %d, want %d", len(parsed.Entries), len(original.Entries))
	}
	for i, e := range parsed.Entries {
		if e.ID != original.Entries[i].ID {
			t.Errorf("entry %d ID: got %d, want %d", i, e.ID, original.Entries[i].ID)
		}
		if !bytes.Equal(e.Data, original.Entries[i].Data) {
			t.Errorf("entry %d data mismatch", i)
		}
	}
}

func TestAppleDoubleJSON(t *testing.T) {
	ad := &AppleDouble{
		Entries: []AppleDoubleEntry{
			{ID: EntryIDFinderInfo, Data: []byte{0x01, 0x02, 0x03}},
		},
	}

	j, err := MarshalAppleDouble(ad)
	if err != nil {
		t.Fatal(err)
	}

	parsed, err := UnmarshalAppleDouble(j)
	if err != nil {
		t.Fatal(err)
	}

	if len(parsed.Entries) != 1 || parsed.Entries[0].ID != EntryIDFinderInfo {
		t.Fatal("JSON round trip failed")
	}
	if !bytes.Equal(parsed.Entries[0].Data, ad.Entries[0].Data) {
		t.Fatal("data mismatch after JSON round trip")
	}
}

func TestDesktopINIRoundTrip(t *testing.T) {
	input := "[.ShellClassInfo]\r\nIconResource=icon.ico,0\r\nInfoTip=My folder\r\n\r\n[ViewState]\r\nMode=4\r\n"

	ini, err := ParseDesktopINI([]byte(input))
	if err != nil {
		t.Fatal(err)
	}

	if ini.Sections[".ShellClassInfo"]["IconResource"] != "icon.ico,0" {
		t.Fatal("IconResource not parsed")
	}
	if ini.Sections["ViewState"]["Mode"] != "4" {
		t.Fatal("ViewState Mode not parsed")
	}

	// Reconstruct
	output := ReconstructDesktopINI(ini)
	if len(output) == 0 {
		t.Fatal("empty reconstruction")
	}

	// Parse again
	ini2, err := ParseDesktopINI(output)
	if err != nil {
		t.Fatal(err)
	}
	if ini2.Sections[".ShellClassInfo"]["IconResource"] != "icon.ico,0" {
		t.Fatal("round trip failed")
	}
}
