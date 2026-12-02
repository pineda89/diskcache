// Command bench writes the same keys to diskcache and to the naive baseline,
// simulating a day of hourly partitions with a fake clock, and prints a
// markdown table: files on disk, heap per key, and Get latency.
package main

import (
	"flag"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/pineda89/diskcache"
	"github.com/pineda89/diskcache/naive"
)

type store interface {
	Put(key string, value []byte) error
	Get(key string) ([]byte, bool, error)
	Close() error
}

var (
	keys      = flag.Int("keys", 1_000_000, "keys to write")
	valueSize = flag.Int("value", 1024, "value size in bytes")
	hours     = flag.Int("hours", 24, "hours to spread the writes over")
	dir       = flag.String("dir", filepath.Join(os.TempDir(), "diskcache-bench"), "data directory")
	gets      = flag.Int("gets", 100_000, "hits and misses to time, each")
	impls     = flag.String("impl", "diskcache,naive", "implementations to run, comma separated")
	noHeader  = flag.Bool("noheader", false, "print rows only")
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func main() {
	flag.Parse()
	if !*noHeader {
		printHeader()
	}
	for _, name := range strings.Split(*impls, ",") {
		if name != "diskcache" && name != "naive" {
			fmt.Fprintln(os.Stderr, "unknown impl", name)
			os.Exit(2)
		}
		if err := run(name); err != nil {
			fmt.Fprintln(os.Stderr, name+":", err)
			os.Exit(1)
		}
	}
}

func printHeader() {
	fmt.Printf("%d keys, %d B values, %d hours\n\n", *keys, *valueSize, *hours)
	fmt.Println("| impl | files | heap B/key | memtable B/key | hit avg | hit p99 | blocks/hit | miss avg | miss p99 | blocks/miss |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|")
}

func run(name string) error {
	sub := filepath.Join(*dir, name)
	if err := os.RemoveAll(sub); err != nil {
		return err
	}
	clk := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	// One hour more than the writes span, so the first hour is still alive
	// when the clock stops at the end of the last one.
	opts := diskcache.Options{TTL: time.Duration(*hours+1) * time.Hour, Now: clk.now}

	heapEmpty := heap()
	var s store
	var dc *diskcache.Cache
	var err error
	if name == "diskcache" {
		dc, err = diskcache.Open(sub, opts)
		s = dc
	} else {
		s, err = naive.Open(sub, opts)
	}
	if err != nil {
		return err
	}
	defer s.Close()

	value := make([]byte, *valueSize)
	for i := range value {
		value[i] = byte(i)
	}
	perHour := (*keys + *hours - 1) / *hours
	memtable := "-"
	for h := range *hours {
		first, last := h*perHour, min((h+1)*perHour, *keys)
		before := heap()
		for i := first; i < last; i++ {
			if err := s.Put(key(i), value); err != nil {
				return err
			}
		}
		if dc != nil && h == *hours-1 && last > first {
			memtable = fmt.Sprintf("%.1f", float64(heap()-before)/float64(last-first))
		}
		// The first access after the hour is over seals it, so the next
		// hour's measure starts without this hour's memtable.
		clk.t = clk.t.Add(time.Hour)
		if _, _, err := s.Get("seal"); err != nil {
			return err
		}
	}
	heapPerKey := float64(heap()-heapEmpty) / float64(*keys)

	files := 0
	err = filepath.WalkDir(sub, func(path string, d fs.DirEntry, err error) error {
		if path != sub {
			files++
		}
		return err
	})
	if err != nil {
		return err
	}

	hit, err := timeGets(s, dc, func(int) string { return key(rand.IntN(*keys)) }, true)
	if err != nil {
		return err
	}
	miss, err := timeGets(s, dc, func(i int) string { return fmt.Sprint("miss", i) }, false)
	if err != nil {
		return err
	}
	fmt.Printf("| %s | %d | %.1f | %s | %s | %s | %s | %s | %s | %s |\n",
		name, files, heapPerKey, memtable, hit.avg, hit.p99, hit.blockReads, miss.avg, miss.p99, miss.blockReads)
	runtime.KeepAlive(s)
	return nil
}

type latency struct {
	avg, p99   string
	blockReads string // index blocks read per Get, diskcache only
}

func timeGets(s store, dc *diskcache.Cache, keyOf func(int) string, wantHit bool) (latency, error) {
	var reads0 int64
	if dc != nil {
		reads0 = dc.Stats().BlockReads
	}
	took := make([]time.Duration, *gets)
	var total time.Duration
	for i := range took {
		k := keyOf(i)
		start := time.Now()
		_, ok, err := s.Get(k)
		took[i] = time.Since(start)
		total += took[i]
		if err != nil {
			return latency{}, err
		}
		if ok != wantHit {
			return latency{}, fmt.Errorf("get %s: found=%v, want %v", k, ok, wantHit)
		}
	}
	slices.Sort(took)
	l := latency{
		avg:        micros(total / time.Duration(len(took))),
		p99:        micros(took[len(took)*99/100]),
		blockReads: "-",
	}
	if dc != nil {
		l.blockReads = fmt.Sprintf("%.4f", float64(dc.Stats().BlockReads-reads0)/float64(len(took)))
	}
	return l, nil
}

// micros prints a duration in microseconds, so every cell shares one unit.
func micros(d time.Duration) string { return fmt.Sprintf("%.2f µs", float64(d)/1e3) }

func key(i int) string { return fmt.Sprint("key", i) }

func heap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}
