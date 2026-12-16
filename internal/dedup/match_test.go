package dedup

import (
	"math/rand"
	"testing"

	"github.com/hranicka/mediatool/internal/vhash"
)

// hashesOf hashes raw frames into signature lists.
func hashesOf(raw []byte) [][vhash.HashLen]byte {
	n := len(raw) / vhash.FrameLen
	out := make([][vhash.HashLen]byte, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, vhash.FrameHash(raw[i*vhash.FrameLen:(i+1)*vhash.FrameLen]))
	}
	return out
}

func randomHashes(rng *rand.Rand, n int) [][vhash.HashLen]byte {
	out := make([][vhash.HashLen]byte, n)
	for i := range out {
		rng.Read(out[i][:])
	}
	return out
}

func TestPositionalFractionExactCopy(t *testing.T) {
	a := hashesOf(framesAt(0, 20))
	b := hashesOf(framesAt(0, 20))
	if got := positionalFraction(a, b, vhash.HashLen*8/5); got != 1 {
		t.Errorf("identical content: got %v, want 1", got)
	}
}

func TestPositionalFractionUnrelated(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	a := hashesOf(framesAt(0, 20))
	b := randomHashes(rng, 20)
	if got := positionalFraction(a, b, vhash.HashLen*8/5); got >= 0.8 {
		t.Errorf("unrelated content: got %v, want < 0.8", got)
	}
}

func TestPositionalFractionOutlierPositions(t *testing.T) {
	// three sample positions landed on different content (scene cuts):
	// the rest still match, so the fraction reports exactly the loss
	a := hashesOf(framesAt(0, 20))
	b := make([][vhash.HashLen]byte, 20)
	copy(b, a)
	rng := rand.New(rand.NewSource(7))
	for _, i := range []int{2, 9, 15} {
		b[i] = a[i]
		rng.Read(b[i][:])
	}
	if got := positionalFraction(a, b, vhash.HashLen*8/5); got != 17.0/20.0 {
		t.Errorf("three bad positions: got %v, want 0.85", got)
	}
}

func TestPositionalFractionEmpty(t *testing.T) {
	a := hashesOf(framesAt(0, 5))
	if got := positionalFraction(a, nil, 100); got != 0 {
		t.Errorf("empty side: got %v, want 0", got)
	}
	if got := positionalFraction(nil, a, 100); got != 0 {
		t.Errorf("empty other side: got %v, want 0", got)
	}
}

func TestPositionalFractionLengthMismatch(t *testing.T) {
	// extraction is all-or-nothing per file, so both sides carry the same
	// count in practice; a mismatched side only compares its common prefix
	a := hashesOf(framesAt(0, 20))
	b := hashesOf(framesAt(0, 6))
	if got := positionalFraction(a, b, vhash.HashLen*8/5); got != 1 {
		t.Errorf("common prefix match: got %v, want 1", got)
	}
}

func TestUnionGroups(t *testing.T) {
	groups := unionGroups(6, [][2]int{{0, 1}, {1, 2}, {3, 4}})
	if len(groups) != 2 {
		t.Fatalf("got %d groups (%v), want 2", len(groups), groups)
	}
	sizes := map[int]bool{}
	for _, g := range groups {
		sizes[len(g)] = true
	}
	if !sizes[3] || !sizes[2] {
		t.Errorf("expected one group of 3 and one of 2: %v", groups)
	}
}

func TestUnionGroupsNoPairs(t *testing.T) {
	if groups := unionGroups(3, nil); len(groups) != 0 {
		t.Errorf("no pairs must yield no groups, got %v", groups)
	}
}
