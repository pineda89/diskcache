package naive

import (
	"testing"
	"time"

	"github.com/pineda89/diskcache"
)

func TestNaivePutGet(t *testing.T) {
	c, err := Open(t.TempDir(), diskcache.Options{TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Put("a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := c.Get("a"); err != nil || !ok || string(got) != "1" {
		t.Fatalf("got %q %v %v", got, ok, err)
	}
	if _, ok, err := c.Get("b"); ok || err != nil {
		t.Fatalf("b: found=%v err=%v", ok, err)
	}
}

func TestNaiveExpiry(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	c, err := Open(t.TempDir(), diskcache.Options{TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Put("a", []byte("1"))
	now = now.Add(time.Hour)
	if _, ok, err := c.Get("a"); ok || err != nil {
		t.Fatalf("found=%v err=%v, want a miss", ok, err)
	}
}
