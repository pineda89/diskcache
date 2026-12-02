package diskcache

import (
	"hash/fnv"
	"math/bits"
)

// A Bloom filter answers "surely not here" or "maybe here", never a false
// "not here". Every sealed partition keeps one in memory, so a lookup asks the
// filter before it touches the partition's index on disk. A miss asks every
// partition, which is why the false positive rate must stay low: each false
// positive costs a block read.
//
// It is a blocked filter: all the probes of a key land in one 64-byte block,
// one cache line, so a lookup costs a single memory access.
const (
	bloomBitsPerKey = 20 // ~0.03% false positives with 7 probes
	bloomProbes     = 7
	bloomBlockWords = 8
	bloomBlockBits  = bloomBlockWords * 64
)

type bloom struct {
	blocks [][bloomBlockWords]uint64
}

func newBloom(keys int) *bloom {
	n := (keys*bloomBitsPerKey + bloomBlockBits - 1) / bloomBlockBits
	return &bloom{blocks: make([][bloomBlockWords]uint64, max(1, n))}
}

// keyHash is the only identity a key has once it is written: the index and
// the filter store the hash, never the key.
//
// shortcut: two keys with the same 64-bit hash return each other's value (odds
// ~3e-4 with 1e8 keys); store the key in the .dat record and compare it if
// that ever matters.
func keyHash(key string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(key))
	return h.Sum64()
}

// probes picks the block and the bit positions of a hash. FNV-1a's bits are not
// uniform enough on their own, so the hash is mixed first (splitmix64's
// finalizer).
func (b *bloom) probes(hash uint64) (*[bloomBlockWords]uint64, uint64) {
	mixed := hash * 0x9e3779b97f4a7c15
	mixed ^= mixed >> 29
	mixed *= 0xbf58476d1ce4e5b9
	mixed ^= mixed >> 32
	block, _ := bits.Mul64(mixed, uint64(len(b.blocks)))
	return &b.blocks[block], mixed*0x94d049bb133111eb ^ hash
}

func (b *bloom) add(hash uint64) {
	block, positions := b.probes(hash)
	for range bloomProbes {
		bit := positions & (bloomBlockBits - 1)
		block[bit/64] |= 1 << (bit % 64)
		positions >>= 9
	}
}

func (b *bloom) mayContain(hash uint64) bool {
	block, positions := b.probes(hash)
	for range bloomProbes {
		bit := positions & (bloomBlockBits - 1)
		if block[bit/64]&(1<<(bit%64)) == 0 {
			return false
		}
		positions >>= 9
	}
	return true
}
