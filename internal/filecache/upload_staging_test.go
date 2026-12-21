package filecache

import (
	"bytes"
	"testing"
)

func storePinned(t *testing.T, c *Cache, id string, body []byte) {
	t.Helper()
	w, err := c.StorePinned(id, int64(len(body)))
	if err != nil {
		t.Fatalf("StorePinned(%s) = %v", id, err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatalf("Write(%s) = %v", id, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close(%s) = %v", id, err)
	}
}

func TestPinnedUploadsSpillFromMemoryToDiskWithoutEviction(t *testing.T) {
	cfg := testConfig(t, t.TempDir())
	cfg.MemoryMaxBytes = 8
	cfg.MemoryMaxFileByte = 8
	cfg.DiskMaxBytes = 16
	c, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	first, second := []byte("12345678"), []byte("abcdefgh")
	storePinned(t, c, "first", first)
	storePinned(t, c, "second", second)

	for id, want := range map[string][]byte{"first": first, "second": second} {
		e, ok := c.OpenPinned(id)
		if !ok {
			t.Fatalf("pinned upload %q disappeared", id)
		}
		if got := readAll(t, e); !bytes.Equal(got, want) {
			t.Fatalf("%s data = %q, want %q", id, got, want)
		}
	}
	if e, ok := c.OpenPinned("second"); !ok || e.Tier != "disk" {
		t.Fatalf("second tier = %v, hit=%v; want disk", e, ok)
	}
}

func TestPinnedUploadSurvivesCacheRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, dir)
	cfg.MemoryMaxBytes = 4
	cfg.MemoryMaxFileByte = 4
	body := []byte("resumable staged payload")
	c, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	storePinned(t, c, "session/part-1", body)

	c2, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := c2.OpenPinned("session/part-1")
	if !ok {
		t.Fatal("staged upload was not restored after restart")
	}
	if got := readAll(t, e); !bytes.Equal(got, body) {
		t.Fatalf("restored data = %q, want %q", got, body)
	}
}

func TestPinnedUploadCapacityOverflowsGracefully(t *testing.T) {
	cfg := testConfig(t, t.TempDir())
	cfg.MemoryMaxBytes = 8
	cfg.MemoryMaxFileByte = 8
	cfg.DiskMaxBytes = 16
	c, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	storePinned(t, c, "memory-part", []byte("12345678"))
	storePinned(t, c, "disk-part", []byte("abcdefgh"))
	// Cache is now at capacity, but uploads must still succeed (overflow).
	storePinned(t, c, "overflow", []byte("x"))
	if _, ok := c.OpenPinned("overflow"); !ok {
		t.Fatal("overflow pinned write was rejected; should have succeeded")
	}
	for id := range map[string]bool{"memory-part": true, "disk-part": true} {
		if _, ok := c.OpenPinned(id); !ok {
			t.Fatalf("active staged part %q was evicted", id)
		}
	}
	// Read-cache writes should be skipped while in overflow.
	if _, err := c.Store("read-entry", 1); err != ErrSkipped {
		t.Fatalf("Store during overflow = %v, want ErrSkipped", err)
	}
	c.DeletePinned("memory-part")
	if _, ok := c.OpenPinned("memory-part"); ok {
		t.Fatal("DeletePinned did not remove the staged part")
	}
}

func TestStatsReportReservedBytesAndSoftOverflow(t *testing.T) {
	cfg := testConfig(t, t.TempDir())
	cfg.MemoryMaxBytes = 2
	cfg.MemoryMaxFileByte = 2
	cfg.DiskMaxBytes = 4
	cfg.DiskMaxFileByte = 32
	c, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	writer, err := c.StorePinned("upload/part-1", 8)
	if err != nil {
		t.Fatalf("StorePinned = %v", err)
	}
	before := c.Stats().Disk
	if before.MaxBytes != 4 || before.ReservedBytes != 8 || !before.OverBudget {
		t.Fatalf("in-flight disk stats = %+v, want max=4 reserved=8 overBudget=true", before)
	}
	if _, err := writer.Write([]byte("12345678")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if after := c.Stats().Disk; after.Bytes != 8 || after.ReservedBytes != 0 || !after.OverBudget {
		t.Fatalf("stored disk stats = %+v, want bytes=8 reserved=0 overBudget=true", after)
	}
}
