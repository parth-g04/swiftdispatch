package h3index

import (
	"testing"

	"swiftdispatch/internal/geo"
)

// Requires cgo (h3-go bundles the C library).
func TestH3Indexer(t *testing.T) {
	ix := New()
	p := geo.Point{Lat: 21.1458, Lng: 79.0882}
	c8 := ix.Cell(p, 8)
	if len(c8) != 15 || c8[0] != '8' {
		t.Fatalf("unexpected cell %q", c8)
	}
	if ix.Parent(c8, 7) != ix.Cell(p, 7) {
		t.Fatal("parent must equal direct res-7 cell")
	}
	if got := len(ix.Disk(c8, 1)); got != 7 {
		t.Fatalf("disk(1) = %d", got)
	}
	if got := len(ix.Disk(c8, 4)); got != 61 {
		t.Fatalf("disk(4) = %d", got)
	}
	if d := geo.HaversineMeters(ix.Center(c8), p); d > 600 {
		t.Fatalf("centre %.0f m away", d)
	}
}
