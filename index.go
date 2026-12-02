package diskcache

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync/atomic"
)

// A sealed partition keeps its index on disk, in a .idx file: one 16-byte
// record per key, sorted by hash, read in 4 KiB blocks.
//
//	key hash (8) | record offset in the .dat (4) | payload length (4)
//
// In memory it keeps only a Bloom filter (~20 bits a key) and the first hash
// of every block (8 bytes per 256 keys). A lookup asks the filter, finds the
// block with a binary search over those hashes, and reads that one block.
const (
	idxRecordSize = 16
	blockRecords  = 256 // 4096 bytes: one read, one page
)

type counters struct {
	blockReads     atomic.Int64
	falsePositives atomic.Int64
}

type sealed struct {
	name     string
	dat, idx *os.File
	filter   *bloom
	// fences[i] is the hash of record i*blockRecords.
	fences []uint64
	count  int
}

// writeIndex writes entries, sorted by hash, to path. Of several entries with
// the same hash it keeps the last one: entries come in write order, and the
// last write wins. It goes through a .tmp file so a crash never leaves a
// half-written index under the real name.
func writeIndex(path string, entries []entry) error {
	sorted := slices.Clone(entries)
	slices.SortStableFunc(sorted, func(a, b entry) int { return cmpHash(a.hash, b.hash) })
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // a no-op once renamed
	w := bufio.NewWriterSize(f, 1<<20)
	var rec [idxRecordSize]byte
	for i, e := range sorted {
		if i+1 < len(sorted) && sorted[i+1].hash == e.hash {
			continue // a later write of the same key follows
		}
		binary.LittleEndian.PutUint64(rec[0:8], e.hash)
		binary.LittleEndian.PutUint32(rec[8:12], e.off)
		binary.LittleEndian.PutUint32(rec[12:16], e.length)
		w.Write(rec[:])
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func cmpHash(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// openSealed opens partition name in dir and rebuilds its filter and fences
// with one sequential read of the .idx. The filter is not stored: rebuilding
// it costs a sequential read and saves a file format.
func openSealed(dir, name string) (*sealed, error) {
	idx, err := os.Open(filepath.Join(dir, name+".idx"))
	if err != nil {
		return nil, err
	}
	dat, err := os.Open(filepath.Join(dir, name+".dat"))
	if err != nil {
		idx.Close()
		return nil, err
	}
	s := &sealed{name: name, dat: dat, idx: idx}
	if err := s.load(); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *sealed) load() error {
	info, err := s.idx.Stat()
	if err != nil {
		return err
	}
	if info.Size()%idxRecordSize != 0 {
		return fmt.Errorf("%s: size %d is not a multiple of %d: %w", s.idx.Name(), info.Size(), idxRecordSize, ErrCorrupt)
	}
	s.count = int(info.Size() / idxRecordSize)
	s.filter = newBloom(s.count)
	s.fences = make([]uint64, 0, (s.count+blockRecords-1)/blockRecords)
	r := bufio.NewReaderSize(io.NewSectionReader(s.idx, 0, info.Size()), 1<<20)
	var rec [idxRecordSize]byte
	for i := range s.count {
		if _, err := io.ReadFull(r, rec[:]); err != nil {
			return err
		}
		hash := binary.LittleEndian.Uint64(rec[0:8])
		s.filter.add(hash)
		if i%blockRecords == 0 {
			s.fences = append(s.fences, hash)
		}
	}
	return nil
}

// find looks hash up: filter, then fences, then one block read.
func (s *sealed) find(hash uint64, c *counters) (entry, bool, error) {
	if !s.filter.mayContain(hash) {
		return entry{}, false, nil
	}
	// The block is the last one whose first hash is <= hash.
	block := sort.Search(len(s.fences), func(i int) bool { return s.fences[i] > hash }) - 1
	if block < 0 {
		c.falsePositives.Add(1) // the filter let through a hash below every key
		return entry{}, false, nil
	}
	n := min(blockRecords, s.count-block*blockRecords)
	buf := make([]byte, n*idxRecordSize)
	c.blockReads.Add(1)
	if _, err := s.idx.ReadAt(buf, int64(block*blockRecords*idxRecordSize)); err != nil {
		return entry{}, false, err
	}
	i := sort.Search(n, func(i int) bool { return binary.LittleEndian.Uint64(buf[i*idxRecordSize:]) >= hash })
	if i == n || binary.LittleEndian.Uint64(buf[i*idxRecordSize:]) != hash {
		c.falsePositives.Add(1)
		return entry{}, false, nil
	}
	rec := buf[i*idxRecordSize:]
	return entry{hash: hash, off: binary.LittleEndian.Uint32(rec[8:12]), length: binary.LittleEndian.Uint32(rec[12:16])}, true, nil
}

func (s *sealed) close() error {
	return errors.Join(s.dat.Close(), s.idx.Close())
}
