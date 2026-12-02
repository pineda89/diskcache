package diskcache

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// writeRecords appends a record per key/value to a new file and returns the
// file, reopened for reading, and the entry of every record.
func writeRecords(t *testing.T, kv ...string) (*os.File, []entry) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "p.dat")
	var data []byte
	var entries []entry
	for i := 0; i < len(kv); i += 2 {
		h := keyHash(kv[i])
		entries = append(entries, entry{hash: h, off: uint32(len(data)), length: uint32(len(kv[i+1]))})
		data = append(data, encodeRecord(h, []byte(kv[i+1]))...)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, entries
}

func TestRecordRoundTrip(t *testing.T) {
	f, e := writeRecords(t, "a", "hello", "b", "")
	got, err := readRecord(f, e[0])
	if err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = readRecord(f, e[1])
	if err != nil || len(got) != 0 {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestReadRecordRejectsWrongHash(t *testing.T) {
	f, e := writeRecords(t, "a", "hello")
	e[0].hash = keyHash("other")
	if _, err := readRecord(f, e[0]); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("want ErrCorrupt, got %v", err)
	}
}

func TestReadRecordRejectsBadCRC(t *testing.T) {
	f, e := writeRecords(t, "a", "hello")
	if _, err := f.WriteAt([]byte("J"), recordHeaderSize); err != nil {
		t.Fatal(err)
	}
	if _, err := readRecord(f, e[0]); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("want ErrCorrupt, got %v", err)
	}
}

func TestScanDatStopsAtTornTail(t *testing.T) {
	f, _ := writeRecords(t, "a", "hello", "b", "world")
	whole, _ := f.Stat()
	torn := encodeRecord(keyHash("c"), []byte("cut short"))[:10]
	if _, err := f.WriteAt(torn, whole.Size()); err != nil {
		t.Fatal(err)
	}
	entries, end, err := scanDat(f)
	if err != nil || len(entries) != 2 || end != whole.Size() {
		t.Fatalf("entries=%d end=%d want 2,%d err=%v", len(entries), end, whole.Size(), err)
	}
	if entries[1].hash != keyHash("b") || entries[1].length != 5 {
		t.Fatalf("second entry %+v", entries[1])
	}
}
