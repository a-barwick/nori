package simhooks

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
)

// SeededRNG wraps a math/rand/v2 PCG stream with deterministic ID generation.
type SeededRNG struct {
	mu    sync.Mutex
	seed  uint64
	rng   *rand.Rand
	idSeq uint64
}

// NewSeededRNG constructs a deterministic PRNG initialized from seed.
func NewSeededRNG(seed uint64) *SeededRNG {
	s2 := seed ^ 0x9e3779b97f4a7c15
	if s2 == 0 {
		s2 = 0x517cc1b727220a95
	}
	return &SeededRNG{
		seed: seed,
		rng:  rand.New(rand.NewPCG(seed, s2)),
	}
}

// Seed returns the original seed used to construct this RNG.
func (r *SeededRNG) Seed() uint64 {
	return r.seed
}

// Uint64 returns a deterministic pseudo-random uint64.
func (r *SeededRNG) Uint64() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.Uint64()
}

// IntN returns a deterministic pseudo-random integer in [0, n).
// Returns 0 when n <= 0.
func (r *SeededRNG) IntN(n int) int {
	if n <= 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.IntN(n)
}

// Float64 returns a deterministic pseudo-random float64 in [0.0, 1.0).
func (r *SeededRNG) Float64() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.Float64()
}

// Bool returns true with probability prob (clamped to [0, 1]).
func (r *SeededRNG) Bool(prob float64) bool {
	if prob <= 0 {
		return false
	}
	if prob >= 1 {
		return true
	}
	return r.Float64() < prob
}

// ID generates a deterministic, URL-safe Nori identifier with the given prefix.
func (r *SeededRNG) ID(prefix string) string {
	clean := sanitizePrefix(prefix)
	r.mu.Lock()
	r.idSeq++
	seq := r.idSeq
	rnd := r.rng.Uint64() & 0xffffffff
	r.mu.Unlock()
	return fmt.Sprintf("%s_%06d_%08x", clean, seq, rnd)
}

// Pick returns a deterministically selected element from items, or the zero
// value if items is empty.
func Pick[T any](rng *SeededRNG, items []T) T {
	var zero T
	if len(items) == 0 || rng == nil {
		return zero
	}
	return items[rng.IntN(len(items))]
}

func sanitizePrefix(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		return "id"
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isPunct := c == '.' || c == '_' || c == '-'
		if isAlpha || isDigit || isPunct {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	res := b.String()
	if res == "" {
		return "id"
	}
	if len(res) > 32 {
		res = res[:32]
	}
	return res
}
