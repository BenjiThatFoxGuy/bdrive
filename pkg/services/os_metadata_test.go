package services

import "testing"

func TestIsOSMetadataFile(t *testing.T) {
	yes := []string{
		".DS_Store", ".ds_store",
		"._femboy base.psd", "._anything",
		"desktop.ini", "Desktop.ini",
		"Thumbs.db", "thumbs.db",
		".Spotlight-V100", ".fseventsd", ".Trashes",
		".TemporaryItems", "__MACOSX", ".apdisk",
		"Icon\r",
		".DocumentRevisions-V100",
		"$RECYCLE.BIN",
		"System Volume Information",
		"ehthumbs.db", "ehthumbs_vista.db",
		".com.apple.timemachine.donotpresent",
		"file.txt:Zone.Identifier",
	}
	no := []string{
		"readme.md", "photo.jpg", ".gitignore", "._",
		"document.pdf", ".hidden_folder", "data.bin",
	}

	for _, name := range yes {
		if !isOSMetadataFile(name) {
			t.Errorf("expected true for %q", name)
		}
	}
	for _, name := range no {
		if isOSMetadataFile(name) {
			t.Errorf("expected false for %q", name)
		}
	}
}
