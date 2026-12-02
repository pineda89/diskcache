// Package naive is the baseline diskcache is measured against: one file per
// key, and an index in memory with an entry per key. Both grow with the
// number of keys, which is the property diskcache gets rid of.
package naive

import (
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pineda89/diskcache"
)

type Cache struct {
	dir string
	ttl time.Duration
	now func() time.Time

	mu      sync.RWMutex
	expires map[string]time.Time
}

func Open(dir string, opts diskcache.Options) (*Cache, error) {
	if opts.TTL <= 0 {
		return nil, errors.New("naive: TTL must be positive")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Cache{dir: dir, ttl: opts.TTL, now: opts.Now, expires: map[string]time.Time{}}, nil
}

// path puts a key's file in the directory of the hour it was written, as the
// original did before segments.
func (c *Cache) path(key string, written time.Time) string {
	h := fnvHash(key)
	return filepath.Join(c.dir, written.UTC().Format("2006010215"), fmt.Sprintf("%016x", h))
}

// shortcut: files of expired or overwritten keys are never deleted; the
// baseline exists only for the benchmark, which never outlives the TTL.
func (c *Cache) Put(key string, value []byte) error {
	now := c.now()
	path := c.path(key, now)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, value, 0o644); err != nil {
		return err
	}
	c.mu.Lock()
	c.expires[key] = now.Add(c.ttl)
	c.mu.Unlock()
	return nil
}

func (c *Cache) Get(key string) ([]byte, bool, error) {
	c.mu.RLock()
	expires, ok := c.expires[key]
	c.mu.RUnlock()
	now := c.now()
	if !ok || !now.Before(expires) {
		return nil, false, nil
	}
	value, err := os.ReadFile(c.path(key, expires.Add(-c.ttl)))
	if err != nil {
		return nil, false, err
	}
	return value, true, nil
}

func (c *Cache) Close() error { return nil }

func fnvHash(key string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(key))
	return h.Sum64()
}
