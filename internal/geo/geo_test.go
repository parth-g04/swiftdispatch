package geo

import (
	"math"
	"math/rand"
	"testing"
)

func TestHaversineKnown(t *testing.T) {
	// Nagpur Zero Mile (21.1497, 79.0806) to Nagpur Railway Station (21.1525, 79.0888) ≈ 0.91 km
	d := HaversineMeters(Point{21.1497, 79.0806}, Point{21.1525, 79.0888})
	if d < 850 || d > 980 {
		t.Fatalf("unexpected distance %.1f", d)
	}
	if HaversineMeters(Point{1, 1}, Point{1, 1}) != 0 {
		t.Fatal("zero distance expected")
	}
}

func TestPolylineRoundTrip(t *testing.T) {
	// Classic example from the Google polyline documentation.
	pts, err := DecodePolyline("_p~iF~ps|U_ulLnnqC_mqNvxq`@", 5)
	if err != nil {
		t.Fatal(err)
	}
	want := []Point{{38.5, -120.2}, {40.7, -120.95}, {43.252, -126.453}}
	if len(pts) != len(want) {
		t.Fatalf("len %d", len(pts))
	}
	for i := range want {
		if math.Abs(pts[i].Lat-want[i].Lat) > 1e-9 || math.Abs(pts[i].Lng-want[i].Lng) > 1e-9 {
			t.Fatalf("pt %d: %+v", i, pts[i])
		}
	}
	if enc := EncodePolyline(want, 5); enc != "_p~iF~ps|U_ulLnnqC_mqNvxq`@" {
		t.Fatalf("encode: %s", enc)
	}
	p6 := EncodePolyline(want, 6)
	back, _ := DecodePolyline(p6, 6)
	if math.Abs(back[2].Lng-(-126.453)) > 1e-9 {
		t.Fatal("precision 6 round trip")
	}
	if _, err := DecodePolyline("_p~iF~ps|U_", 5); err == nil {
		t.Fatal("expected truncation error")
	}
}

func TestPathInterpolation(t *testing.T) {
	// An L-shaped path: 1 km north then 1 km east.
	a := Point{21.10, 79.05}
	b := Offset(a, 0, 1000)
	c := Offset(b, 1000, 0)
	p := NewPath([]Point{a, b, c})
	if math.Abs(p.LengthMeters()-2000) > 2 {
		t.Fatalf("length %.2f", p.LengthMeters())
	}
	mid := p.PositionAt(500)
	if d := HaversineMeters(mid, Offset(a, 0, 500)); d > 1 {
		t.Fatalf("500m off by %.2f", d)
	}
	corner := p.PositionAt(1000)
	if d := HaversineMeters(corner, b); d > 1 {
		t.Fatalf("corner off by %.2f", d)
	}
	q := p.PositionAt(1500)
	if d := HaversineMeters(q, Offset(b, 500, 0)); d > 1 {
		t.Fatalf("1500m off by %.2f", d)
	}
	if p.PositionAt(-5) != a || p.PositionAt(1e9) != c {
		t.Fatal("clamping")
	}
	if (&Path{}).PositionAt(3) != (Point{}) {
		t.Fatal("empty path")
	}
}

func TestHexGrid(t *testing.T) {
	h := NewHexGrid(21.15)
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 2000; i++ {
		p := NagpurBBox.Random(rng)
		c := h.Cell(p, 8)
		// the point must be within one edge length of its cell centre
		if d := HaversineMeters(p, h.Center(c)); d > edgeMeters(8)*1.01 {
			t.Fatalf("point %.0fm from centre", d)
		}
		if h.Cell(h.Center(c), 8) != c {
			t.Fatal("centre must map back to the same cell")
		}
	}
	c := h.Cell(Point{21.15, 79.08}, 8)
	for k, want := range []int{1, 7, 19, 37, 61} {
		if got := len(h.Disk(c, k)); got != want {
			t.Fatalf("disk k=%d: %d cells, want %d", k, got, want)
		}
	}
	// neighbours are ~sqrt(3)*edge apart
	for _, n := range h.Disk(c, 1) {
		if n == c {
			continue
		}
		d := HaversineMeters(h.Center(c), h.Center(n))
		if math.Abs(d-math.Sqrt(3)*edgeMeters(8)) > 5 {
			t.Fatalf("neighbour distance %.1f", d)
		}
	}
	if p := h.Parent(c, 6); p[:3] != "hx6" {
		t.Fatalf("parent %s", p)
	}
}
