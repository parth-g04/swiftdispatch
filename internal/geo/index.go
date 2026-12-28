package geo

import (
	"fmt"
	"math"
)

// Resolutions used throughout the system (H3 numbering).
const (
	ResZone   = 6 // dispatch batching zone
	ResSurge  = 7 // surge pricing cell
	ResDriver = 8 // driver index cell
)

// Indexer maps coordinates to hierarchical hexagonal cells.
// Production uses Uber H3 (internal/h3index); HexGrid below is a
// dependency-free stand-in with H3-like cell sizes for unit tests and
// offline experiments on machines without cgo.
type Indexer interface {
	Name() string
	Cell(p Point, res int) string
	Parent(cell string, res int) string
	// Disk returns every cell within k rings of cell (including cell).
	Disk(cell string, k int) []string
	Center(cell string) Point
}

// HexGrid is a pointy-top axial hexagon grid on a local equirectangular
// projection around RefLat. Cell ids look like "hx8:12:-5".
type HexGrid struct {
	RefLat float64
}

func NewHexGrid(refLat float64) *HexGrid { return &HexGrid{RefLat: refLat} }

func (h *HexGrid) Name() string { return "hexgrid" }

// edgeMeters approximates the H3 average edge length per resolution
// (res 8 ≈ 0.53 km, res 7 ≈ 1.4 km, res 6 ≈ 3.7 km).
func edgeMeters(res int) float64 {
	return 1281256.0 / math.Pow(math.Sqrt(7), float64(res))
}

func (h *HexGrid) project(p Point) (x, y float64) {
	x = toRad(p.Lng) * earthRadiusMeters * math.Cos(toRad(h.RefLat))
	y = toRad(p.Lat) * earthRadiusMeters
	return
}

func (h *HexGrid) unproject(x, y float64) Point {
	lat := y / earthRadiusMeters * 180 / math.Pi
	lng := x / (earthRadiusMeters * math.Cos(toRad(h.RefLat))) * 180 / math.Pi
	return Point{Lat: lat, Lng: lng}
}

func (h *HexGrid) Cell(p Point, res int) string {
	s := edgeMeters(res)
	x, y := h.project(p)
	q := (math.Sqrt(3)/3*x - y/3) / s
	r := (2.0 / 3 * y) / s
	qi, ri := cubeRound(q, r)
	return fmt.Sprintf("hx%d:%d:%d", res, qi, ri)
}

func cubeRound(q, r float64) (int, int) {
	x, z := q, r
	y := -x - z
	rx, ry, rz := math.Round(x), math.Round(y), math.Round(z)
	dx, dy, dz := math.Abs(rx-x), math.Abs(ry-y), math.Abs(rz-z)
	if dx > dy && dx > dz {
		rx = -ry - rz
	} else if dy <= dz {
		rz = -rx - ry
	}
	return int(rx), int(rz)
}

func parseHex(cell string) (res, q, r int, ok bool) {
	n, err := fmt.Sscanf(cell, "hx%d:%d:%d", &res, &q, &r)
	return res, q, r, err == nil && n == 3
}

func (h *HexGrid) Center(cell string) Point {
	res, q, r, ok := parseHex(cell)
	if !ok {
		return Point{}
	}
	s := edgeMeters(res)
	x := s * math.Sqrt(3) * (float64(q) + float64(r)/2)
	y := s * 1.5 * float64(r)
	return h.unproject(x, y)
}

func (h *HexGrid) Parent(cell string, res int) string {
	cres, _, _, ok := parseHex(cell)
	if !ok || res >= cres {
		return cell
	}
	return h.Cell(h.Center(cell), res)
}

func (h *HexGrid) Disk(cell string, k int) []string {
	res, q, r, ok := parseHex(cell)
	if !ok {
		return nil
	}
	out := make([]string, 0, 1+3*k*(k+1))
	for dq := -k; dq <= k; dq++ {
		for dr := max(-k, -dq-k); dr <= min(k, -dq+k); dr++ {
			out = append(out, fmt.Sprintf("hx%d:%d:%d", res, q+dq, r+dr))
		}
	}
	return out
}
