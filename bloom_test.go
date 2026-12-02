package diskcache

import (
	"fmt"
	"testing"
)

func TestBloomNoFalseNegatives(t *testing.T) {
	b := newBloom(100_000)
	for i := range 100_000 {
		b.add(keyHash(fmt.Sprint("k", i)))
	}
	for i := range 100_000 {
		if !b.mayContain(keyHash(fmt.Sprint("k", i))) {
			t.Fatalf("false negative for k%d", i)
		}
	}
}

func TestBloomFalsePositiveRate(t *testing.T) {
	b := newBloom(100_000)
	for i := range 100_000 {
		b.add(keyHash(fmt.Sprint("k", i)))
	}
	fp := 0
	for i := range 1_000_000 {
		if b.mayContain(keyHash(fmt.Sprint("miss", i))) {
			fp++
		}
	}
	rate := float64(fp) / 1e6
	t.Logf("false positive rate %.5f", rate)
	if rate > 0.001 {
		t.Fatalf("false positive rate %.5f > 0.001", rate)
	}
}
