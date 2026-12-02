package diskcache

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
)

// A .dat file holds every payload of one partition, appended one after the
// other. One file per partition instead of one per key keeps the number of
// inodes bounded by the number of partitions, not by the number of keys.
//
// Record layout, little endian:
//
//	magic "DCS1" (4) | key hash (8) | payload length (4) | payload crc32 (4) | payload
//
// The hash lets the index be rebuilt from the .dat alone. The magic, hash and
// crc turn a wrong offset or a torn write into an error instead of someone
// else's bytes.
const recordHeaderSize = 20

var recordMagic = [4]byte{'D', 'C', 'S', '1'}

var ErrCorrupt = errors.New("diskcache: corrupt record")

// entry locates a record: off is where its header starts, length is the
// payload's. It is also the 16-byte record of the index.
type entry struct {
	hash   uint64
	off    uint32
	length uint32
}

func encodeRecord(hash uint64, value []byte) []byte {
	b := make([]byte, recordHeaderSize+len(value))
	copy(b[0:4], recordMagic[:])
	binary.LittleEndian.PutUint64(b[4:12], hash)
	binary.LittleEndian.PutUint32(b[12:16], uint32(len(value)))
	binary.LittleEndian.PutUint32(b[16:20], crc32.ChecksumIEEE(value))
	copy(b[recordHeaderSize:], value)
	return b
}

// checkHeader validates a header against what the caller expects to find.
func checkHeader(h []byte, hash uint64, length uint32) bool {
	return [4]byte(h[0:4]) == recordMagic &&
		binary.LittleEndian.Uint64(h[4:12]) == hash &&
		binary.LittleEndian.Uint32(h[12:16]) == length
}

// readRecord reads header and payload in one ReadAt and returns the payload.
func readRecord(f *os.File, e entry) ([]byte, error) {
	b := make([]byte, recordHeaderSize+int(e.length))
	if _, err := f.ReadAt(b, int64(e.off)); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s at %d: %w", f.Name(), e.off, ErrCorrupt)
		}
		return nil, err
	}
	payload := b[recordHeaderSize:]
	if !checkHeader(b, e.hash, e.length) || binary.LittleEndian.Uint32(b[16:20]) != crc32.ChecksumIEEE(payload) {
		return nil, fmt.Errorf("%s at %d: %w", f.Name(), e.off, ErrCorrupt)
	}
	return payload, nil
}

// scanDat reads a .dat from the start and returns the entry of every valid
// record, in write order, and the offset where the valid prefix ends. It stops
// at the first incomplete or invalid record: after a crash, the tail of the
// file may hold a half-written one.
func scanDat(f *os.File) ([]entry, int64, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, info.Size()), 1<<20)
	var entries []entry
	var end int64
	header := make([]byte, recordHeaderSize)
	var payload []byte
	for {
		if _, err := io.ReadFull(r, header); err != nil {
			return entries, end, ignoreEOF(err)
		}
		hash := binary.LittleEndian.Uint64(header[4:12])
		length := binary.LittleEndian.Uint32(header[12:16])
		// A torn header can claim any length: check it against the file
		// before allocating it.
		if !checkHeader(header, hash, length) || end+recordHeaderSize+int64(length) > info.Size() {
			return entries, end, nil
		}
		if cap(payload) < int(length) {
			payload = make([]byte, length)
		}
		payload = payload[:length]
		if _, err := io.ReadFull(r, payload); err != nil {
			return entries, end, ignoreEOF(err)
		}
		if binary.LittleEndian.Uint32(header[16:20]) != crc32.ChecksumIEEE(payload) {
			return entries, end, nil
		}
		entries = append(entries, entry{hash: hash, off: uint32(end), length: length})
		end += recordHeaderSize + int64(length)
	}
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}
	return err
}
