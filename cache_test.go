package diskcache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock {
	return &clock{t: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)}
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func open(t *testing.T, dir string, clk *clock, ttl time.Duration) *Cache {
	t.Helper()
	c, err := Open(dir, Options{TTL: ttl, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func mustPut(t *testing.T, c *Cache, key, value string) {
	t.Helper()
	if err := c.Put(key, []byte(value)); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
}

func wantGet(t *testing.T, c *Cache, key, value string) {
	t.Helper()
	got, ok, err := c.Get(key)
	if err != nil || !ok || string(got) != value {
		t.Fatalf("get %s: got %q found=%v err=%v, want %q", key, got, ok, err, value)
	}
}

func wantMiss(t *testing.T, c *Cache, key string) {
	t.Helper()
	got, ok, err := c.Get(key)
	if err != nil || ok || got != nil {
		t.Fatalf("get %s: got %q found=%v err=%v, want a miss", key, got, ok, err)
	}
}

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

func TestPutGetOpenPartition(t *testing.T) {
	c := open(t, t.TempDir(), newClock(), 24*time.Hour)
	mustPut(t, c, "a", "1")
	wantGet(t, c, "a", "1")
	if s := c.Stats(); s.MemtableKeys != 1 {
		t.Fatalf("stats %+v", s)
	}
}

func TestGetMiss(t *testing.T) {
	c := open(t, t.TempDir(), newClock(), 24*time.Hour)
	wantMiss(t, c, "zzz")
}

func TestGetAfterSeal(t *testing.T) {
	dir, clk := t.TempDir(), newClock()
	c := open(t, dir, clk, 24*time.Hour)
	mustPut(t, c, "a", "1")
	clk.advance(time.Hour)
	wantGet(t, c, "a", "1")
	if s := c.Stats(); s.Sealed != 1 || s.MemtableKeys != 0 {
		t.Fatalf("stats %+v", s)
	}
	if !exists(dir, "2026120110.idx") {
		t.Fatal("2026120110.idx not written")
	}
}

func TestNewerPartitionWins(t *testing.T) {
	clk := newClock()
	c := open(t, t.TempDir(), clk, 24*time.Hour)
	mustPut(t, c, "a", "old")
	clk.advance(time.Hour)
	mustPut(t, c, "a", "new")
	clk.advance(time.Hour)
	wantGet(t, c, "a", "new")
}

func TestSameKeyTwiceInHourLastWins(t *testing.T) {
	clk := newClock()
	c := open(t, t.TempDir(), clk, 24*time.Hour)
	mustPut(t, c, "a", "first")
	mustPut(t, c, "a", "second")
	clk.advance(time.Hour)
	wantGet(t, c, "a", "second")
}

func TestExpiry(t *testing.T) {
	dir, clk := t.TempDir(), newClock()
	c := open(t, dir, clk, 2*time.Hour)
	mustPut(t, c, "a", "1") // 10:15, partition 10:00-11:00
	clk.advance(2 * time.Hour)
	wantGet(t, c, "a", "1") // 12:15 < 11:00 + 2h
	clk.advance(time.Hour)
	wantMiss(t, c, "a") // 13:15 >= 13:00
	if exists(dir, "2026120110.dat") || exists(dir, "2026120110.idx") {
		t.Fatal("expired partition still on disk")
	}
}

func TestReopenSameHour(t *testing.T) {
	dir, clk := t.TempDir(), newClock()
	c := open(t, dir, clk, 24*time.Hour)
	mustPut(t, c, "a", "1")
	c.Close()
	c = open(t, dir, clk, 24*time.Hour)
	wantGet(t, c, "a", "1")
	mustPut(t, c, "b", "2")
	wantGet(t, c, "b", "2")
}

func TestReopenAfterCrashMidSeal(t *testing.T) {
	dir, clk := t.TempDir(), newClock()
	c := open(t, dir, clk, 24*time.Hour)
	mustPut(t, c, "a", "1")
	c.Close()
	if err := os.WriteFile(filepath.Join(dir, "2026120110.idx.tmp"), []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
	clk.advance(time.Hour)
	c = open(t, dir, clk, 24*time.Hour)
	wantGet(t, c, "a", "1")
	if exists(dir, "2026120110.idx.tmp") || !exists(dir, "2026120110.idx") {
		t.Fatal("want the .tmp removed and the partition sealed")
	}
}

func TestTornTailTruncated(t *testing.T) {
	dir, clk := t.TempDir(), newClock()
	c := open(t, dir, clk, 24*time.Hour)
	mustPut(t, c, "a", "1")
	mustPut(t, c, "b", "2")
	c.Close()
	path := filepath.Join(dir, "2026120110.dat")
	before, _ := os.Stat(path)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.Write([]byte("garbage"))
	f.Close()
	c = open(t, dir, clk, 24*time.Hour)
	wantGet(t, c, "a", "1")
	wantGet(t, c, "b", "2")
	if after, _ := os.Stat(path); after.Size() != before.Size() {
		t.Fatalf("size %d, want %d", after.Size(), before.Size())
	}
	mustPut(t, c, "c", "3")
	wantGet(t, c, "c", "3")
}

func TestClockGoesBackwards(t *testing.T) {
	clk := newClock()
	c := open(t, t.TempDir(), clk, 24*time.Hour)
	mustPut(t, c, "a", "1")
	clk.advance(-time.Hour)
	mustPut(t, c, "b", "2")
	wantGet(t, c, "a", "1")
	wantGet(t, c, "b", "2")
	if s := c.Stats(); s.Sealed != 0 {
		t.Fatalf("stats %+v", s)
	}
}

func TestPartitionFull(t *testing.T) {
	old := maxPartitionBytes
	maxPartitionBytes = 100
	t.Cleanup(func() { maxPartitionBytes = old })
	c := open(t, t.TempDir(), newClock(), 24*time.Hour)
	mustPut(t, c, "a", string(make([]byte, 50)))
	if err := c.Put("b", make([]byte, 50)); err == nil {
		t.Fatal("want an error once the partition is full")
	}
	wantGet(t, c, "a", string(make([]byte, 50)))
	wantMiss(t, c, "b")
}

func TestEmptyValue(t *testing.T) {
	clk := newClock()
	c := open(t, t.TempDir(), clk, 24*time.Hour)
	mustPut(t, c, "a", "")
	wantGet(t, c, "a", "")
	clk.advance(time.Hour)
	got, ok, err := c.Get("a")
	if err != nil || !ok || got == nil || len(got) != 0 {
		t.Fatalf("got %v found=%v err=%v", got, ok, err)
	}
}

func TestConcurrentPutGetAcrossRotation(t *testing.T) {
	clk := newClock()
	c := open(t, t.TempDir(), clk, 24*time.Hour)
	done := make(chan struct{})
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				key := fmt.Sprint("k", (g*1000+i)%1000)
				if err := c.Put(key, []byte(key)); err != nil {
					errs <- err
					return
				}
				got, ok, err := c.Get(key)
				if err != nil || (ok && string(got) != key) {
					errs <- errors.Join(err, fmt.Errorf("%s: got %q", key, got))
					return
				}
			}
		}()
	}
	for range 30 {
		time.Sleep(5 * time.Millisecond)
		clk.advance(time.Hour)
	}
	close(done)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestFailedExpiryDoesNotJamLaterRotations(t *testing.T) {
	dir, clk := t.TempDir(), newClock()
	c := open(t, dir, clk, time.Hour)
	mustPut(t, c, "a", "1") // partition 10, expires at 12:00
	clk.advance(time.Hour)
	mustPut(t, c, "b", "2") // seals 10
	// Make removing 10's .idx fail: a non-empty directory under its name.
	idx := filepath.Join(dir, "2026120110.idx")
	os.Remove(idx)
	os.MkdirAll(filepath.Join(idx, "x"), 0o755)
	clk.advance(time.Hour)
	c.Put("c", []byte("3")) // expiring 10 fails here
	clk.advance(time.Hour)
	if err := c.Put("d", []byte("4")); err != nil {
		t.Fatalf("a failed expiry broke the next rotation: %v", err)
	}
	wantGet(t, c, "d", "4")
}

func TestGetServesReadsWhenSealFails(t *testing.T) {
	dir, clk := t.TempDir(), newClock()
	c := open(t, dir, clk, 24*time.Hour)
	mustPut(t, c, "a", "1")
	// writeIndex cannot create its .tmp: a directory is in the way.
	os.Mkdir(filepath.Join(dir, "2026120110.idx.tmp"), 0o755)
	clk.advance(time.Hour)
	wantGet(t, c, "a", "1")
	if err := c.Put("b", []byte("2")); err == nil {
		t.Fatal("Put must report the failed seal")
	}
}

func TestFailedSealLeavesNoStaleIndex(t *testing.T) {
	dir, clk := t.TempDir(), newClock()
	c := open(t, dir, clk, 24*time.Hour)
	mustPut(t, c, "a", "1")
	// openSealed cannot reopen the .dat, after writeIndex has succeeded.
	dat := filepath.Join(dir, "2026120110.dat")
	os.Chmod(dat, 0o200)
	t.Cleanup(func() { os.Chmod(dat, 0o644) })
	clk.advance(time.Hour)
	if err := c.Put("b", []byte("2")); err == nil {
		t.Fatal("want the failed seal reported")
	}
	if exists(dir, "2026120110.idx") {
		t.Fatal("a failed seal left an .idx for the partition still open")
	}
}
