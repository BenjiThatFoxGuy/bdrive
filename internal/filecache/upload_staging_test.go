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
