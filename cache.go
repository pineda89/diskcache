// Package diskcache is a single-process cache that keeps payloads on disk, one
// file per hour, and keeps in memory about 2.5 bytes per key thanks to a Bloom
// filter per sealed hour. See docs/design.md.
package diskcache

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Partitions are UTC hours, named so that names sort like times.
const partitionLayout = "2006010215"

// shortcut: 4 GiB per partition because index offsets are u32, widen them to
// u64 if one hour can take more than that.
var maxPartitionBytes int64 = math.MaxUint32

var (
	ErrPartitionFull = errors.New("diskcache: partition is full")
	ErrClosed        = errors.New("diskcache: closed")
)

type Options struct {
	// TTL is how long a key lives, rounded up to whole hours. A key written
	// in hour h is dropped with its whole partition at h + 1h + TTL, so it
	// lives between TTL and TTL + 1h.
	TTL time.Duration
	// Now is the clock, time.Now if nil. Tests and the benchmark replace it to
	// live a day in seconds.
	Now func() time.Time
}

type Stats struct {
	MemtableKeys int   // keys of the open hour, the only ones indexed in memory
	Sealed       int   // sealed partitions on disk
	BlockReads   int64 // index blocks read from disk
	// FalsePositives counts the times the filter said "maybe" for a key the
	// partition does not have.
	FalsePositives int64
}

type Cache struct {
	dir string
	ttl time.Duration
	now func() time.Time

	mu sync.RWMutex
	// The open partition: its .dat, where the next record goes, and its
	// index, kept in memory until the hour is over.
	cur string
	dat *os.File
	end int64
	mem map[uint64]entry
	// Sealed partitions, oldest first.
	sealed []*sealed
	stats  counters
}

// Open opens or creates a cache in dir. The .dat files are the source of
// truth: an hour without its .idx (a crash while sealing) is sealed again,
// and the open hour's index is rebuilt by reading its .dat.
func Open(dir string, opts Options) (*Cache, error) {
	if opts.TTL <= 0 {
		return nil, errors.New("diskcache: TTL must be positive")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	c := &Cache{dir: dir, ttl: opts.TTL.Truncate(time.Hour), now: opts.Now}
	if c.ttl < opts.TTL {
		c.ttl += time.Hour
	}
	if err := c.load(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Cache) load() error {
	tmps, err := filepath.Glob(filepath.Join(c.dir, "*.idx.tmp"))
	if err != nil {
		return err
	}
	for _, tmp := range tmps {
		if err := os.Remove(tmp); err != nil {
			return err
		}
	}
	dats, err := filepath.Glob(filepath.Join(c.dir, "*.dat"))
	if err != nil {
		return err
	}
	var names []string
	for _, dat := range dats {
		names = append(names, strings.TrimSuffix(filepath.Base(dat), ".dat"))
	}
	slices.Sort(names)

	now := c.now()
	// If the clock went back, keep writing to the newest partition rather
	// than to one older than what is already sealed.
	open := hourName(now)
	if len(names) > 0 && names[len(names)-1] > open {
		open = names[len(names)-1]
	}
	cutoff := c.cutoff(now)
	for _, name := range names {
		switch {
		case name == open:
		case name <= cutoff:
			if err := c.remove(name); err != nil {
				return err
			}
		default:
			if err := c.sealFromDat(name); err != nil {
				return err
			}
		}
	}
	// The open partition is rebuilt from its .dat, so an .idx of it is stale.
	if err := os.Remove(c.path(open, ".idx")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return c.openPartition(open)
}

// sealFromDat opens a past partition, writing its .idx first if a crash left
// it without one.
func (c *Cache) sealFromDat(name string) error {
	if _, err := os.Stat(c.path(name, ".idx")); errors.Is(err, os.ErrNotExist) {
		f, err := os.Open(c.path(name, ".dat"))
		if err != nil {
			return err
		}
		entries, _, err := scanDat(f)
		f.Close()
		if err != nil {
			return err
		}
		if err := writeIndex(c.path(name, ".idx"), entries); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	s, err := openSealed(c.dir, name)
	if err != nil {
		return err
	}
	c.sealed = append(c.sealed, s)
	return nil
}

// openPartition opens name for writing and rebuilds its index from the .dat,
// cutting off a torn tail so the next record starts at a clean offset.
func (c *Cache) openPartition(name string) error {
	f, err := os.OpenFile(c.path(name, ".dat"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	entries, end, err := scanDat(f)
	if err == nil {
		err = f.Truncate(end)
	}
	if err != nil {
		f.Close()
		return err
	}
	c.cur, c.dat, c.end = name, f, end
	c.mem = make(map[uint64]entry, len(entries))
	for _, e := range entries {
		c.mem[e.hash] = e // in write order: the last write wins
	}
	return nil
}

// rotateLocked seals the open partition once its hour is over, then drops the
// partitions that expired. A clock that went back changes nothing.
func (c *Cache) rotateLocked(now time.Time) error {
	name := hourName(now)
	if name <= c.cur {
		return nil
	}
	entries := make([]entry, 0, len(c.mem))
	for _, e := range c.mem {
		entries = append(entries, e)
	}
	if err := writeIndex(c.path(c.cur, ".idx"), entries); err != nil {
		return err
	}
	s, err := openSealed(c.dir, c.cur)
	if err != nil {
		// The .dat is the truth: an .idx of the partition still open would
		// hide every later write from a restart in a later hour.
		return errors.Join(err, os.Remove(c.path(c.cur, ".idx")))
	}
	c.sealed = append(c.sealed, s)
	// s reads the .dat through its own handle, so a failed Close of the
	// write handle is reported but does not stop the rotation.
	closeErr := c.dat.Close()
	if err := c.openPartition(name); err != nil {
		// Without an open partition nothing can be written: the cache answers
		// ErrClosed until it is opened again, and Open rebuilds everything.
		c.dat = nil
		return errors.Join(closeErr, err)
	}
	// An expired partition leaves the list even if removing its files fails,
	// so one bad file cannot stop every later expiry.
	cutoff := c.cutoff(now)
	var errs []error
	for len(c.sealed) > 0 && c.sealed[0].name <= cutoff {
		s := c.sealed[0]
		c.sealed = c.sealed[1:]
		errs = append(errs, s.close(), c.remove(s.name))
	}
	return errors.Join(append(errs, closeErr)...)
}

// Put stores value under key. It does not fsync: this is a cache, and losing
// the last writes in a crash is acceptable.
func (c *Cache) Put(key string, value []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dat == nil {
		return ErrClosed
	}
	if err := c.rotateLocked(c.now()); err != nil {
		return err
	}
	size := int64(recordHeaderSize + len(value))
	if c.end+size > maxPartitionBytes {
		return fmt.Errorf("%s: %w", c.cur, ErrPartitionFull)
	}
	hash := keyHash(key)
	rec := encodeRecord(hash, value)
	// On error end does not move, so the next record overwrites what this
	// one left.
	if _, err := c.dat.WriteAt(rec, c.end); err != nil {
		return err
	}
	c.mem[hash] = entry{hash: hash, off: uint32(c.end), length: uint32(len(value))}
	c.end += size
	return nil
}

// Get returns the newest value stored under key. A key is looked up in the
// open hour first, then in each sealed hour from newest to oldest; the first
// one that has it wins.
func (c *Cache) Get(key string) ([]byte, bool, error) {
	hash := keyHash(key)
	for {
		c.mu.RLock()
		if c.dat == nil {
			c.mu.RUnlock()
			return nil, false, ErrClosed
		}
		now := c.now()
		if hourName(now) > c.cur {
			c.mu.RUnlock()
			c.mu.Lock()
			if err := c.rotateLocked(now); err != nil && c.dat != nil {
				// The seal failed (a full disk, say) but the data is still
				// there: serve the read and leave the error to Put.
				value, ok, err := c.getLocked(hash, now)
				c.mu.Unlock()
				return value, ok, err
			}
			c.mu.Unlock()
			continue
		}
		// The read lock is held through the disk reads, so rotation can
		// never close a file a lookup is reading.
		value, ok, err := c.getLocked(hash, now)
		c.mu.RUnlock()
		return value, ok, err
	}
}

func (c *Cache) getLocked(hash uint64, now time.Time) ([]byte, bool, error) {
	if e, ok := c.mem[hash]; ok {
		value, err := readRecord(c.dat, e)
		return value, err == nil, err
	}
	cutoff := c.cutoff(now)
	for _, s := range slices.Backward(c.sealed) {
		if s.name <= cutoff {
			break // this one and every older one expired
		}
		e, ok, err := s.find(hash, &c.stats)
		if err != nil {
			return nil, false, err
		}
		if ok {
			value, err := readRecord(s.dat, e)
			return value, err == nil, err
		}
	}
	return nil, false, nil
}

func (c *Cache) Stats() Stats {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Stats{
		MemtableKeys:   len(c.mem),
		Sealed:         len(c.sealed),
		BlockReads:     c.stats.blockReads.Load(),
		FalsePositives: c.stats.falsePositives.Load(),
	}
}

// Close closes every file. The open hour is not sealed: Open rebuilds it from
// its .dat.
func (c *Cache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	if c.dat != nil {
		errs = append(errs, c.dat.Close())
		c.dat = nil
	}
	for _, s := range c.sealed {
		errs = append(errs, s.close())
	}
	c.sealed = nil
	return errors.Join(errs...)
}

func (c *Cache) path(name, ext string) string {
	return filepath.Join(c.dir, name+ext)
}

func (c *Cache) remove(name string) error {
	for _, ext := range []string{".idx", ".dat"} {
		if err := os.Remove(c.path(name, ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// cutoff is the newest partition that is expired at now: one that starts at
// h expires at h + 1h + TTL.
func (c *Cache) cutoff(now time.Time) string {
	return hourName(now.Add(-c.ttl - time.Hour))
}

func hourName(t time.Time) string {
	return t.UTC().Format(partitionLayout)
}
