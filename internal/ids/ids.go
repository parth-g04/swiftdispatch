// Package ids generates UUIDv4 strings. Services use crypto randomness;
// the simulator uses a seeded generator so runs are reproducible.
package ids

import (
	crand "crypto/rand"
	"fmt"
	"math/rand"
	"sync"
)

type Generator interface {
	New() string
}

func format(b [16]byte) string {
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Crypto uses crypto/rand.
type Crypto struct{}

func (Crypto) New() string {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic(err)
	}
	return format(b)
}

// Seeded is deterministic for a given seed. Safe for concurrent use.
type Seeded struct {
	mu  sync.Mutex
	rng *rand.Rand
}

func NewSeeded(seed int64) *Seeded { return &Seeded{rng: rand.New(rand.NewSource(seed))} }

func (s *Seeded) New() string {
	var b [16]byte
	s.mu.Lock()
	for i := range b {
		b[i] = byte(s.rng.Intn(256))
	}
	s.mu.Unlock()
	return format(b)
}

// Valid reports whether s looks like a canonical UUID.
func Valid(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}
