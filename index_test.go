package diskcache

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// sealEntries writes entries as the index of partition "p" in a new dir, with
// an empty .dat beside it, and opens it.
func sealEntries(t *testing.T, entries []entry) *sealed {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "p.dat"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeIndex(filepath.Join(dir, "p.idx"), entries); err != nil {
		t.Fatal(err)
	}
	s, err := openSealed(dir, "p")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.close() })
	return s
}

func TestIndexFindAcrossBlocks(t *testing.T) {
	var entries []entry
	for i := range 1000 { // 3 full blocks of 256 and a short one
		entries = append(entries, entry{hash: keyHash(fmt.Sprint("k", i)), off: uint32(i * 10), length: uint32(i)})
	}
	s := sealEntries(t, entries)
	var c counters
	for i := range 1000 {
		e, ok, err := s.find(keyHash(fmt.Sprint("k", i)), &c)
		if err != nil || !ok || e.off != uint32(i*10) || e.length != uint32(i) {
			t.Fatalf("k%d: %+v %v %v", i, e, ok, err)
		}
	}
	if _, ok, err := s.find(keyHash("nope"), &c); ok || err != nil {
		t.Fatalf("nope: found=%v err=%v", ok, err)
	}
}

func TestIndexKeepsLastDuplicate(t *testing.T) {
	h := keyHash("a")
	s := sealEntries(t, []entry{{h, 0, 1}, {keyHash("b"), 50, 1}, {h, 100, 2}})
	e, ok, err := s.find(h, &counters{})
	if err != nil || !ok || e.off != 100 {
		t.Fatalf("got %+v %v %v, want off 100", e, ok, err)
	}
	if s.count != 2 {
		t.Fatalf("count %d, want 2", s.count)
	}
}

func TestIndexMissUsuallySkipsDisk(t *testing.T) {
	var entries []entry
	for i := range 10_000 {
		entries = append(entries, entry{hash: keyHash(fmt.Sprint("k", i))})
	}
	s := sealEntries(t, entries)
	var c counters
	for i := range 10_000 {
		s.find(keyHash(fmt.Sprint("miss", i)), &c)
	}
	if n := c.blockReads.Load(); n >= 10 {
		t.Fatalf("%d block reads for 10000 misses", n)
	}
	if c.falsePositives.Load() != c.blockReads.Load() {
		t.Fatalf("every block read of a miss is a false positive")
	}
}

func TestWriteIndexLeavesNoTmp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.idx")
	if err := writeIndex(path, []entry{{1, 0, 0}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("tmp left behind: %v", err)
	}
}
