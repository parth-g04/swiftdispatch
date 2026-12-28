// Package h3index implements geo.Indexer with Uber's H3 (github.com/uber/h3-go/v4,
// cgo). Cell ids are the standard 15-character hex strings, so the web map
// can render them directly with deck.gl's H3HexagonLayer.
package h3index

import (
	"github.com/uber/h3-go/v4"

	"swiftdispatch/internal/geo"
)

type Indexer struct{}

func New() *Indexer { return &Indexer{} }

func (*Indexer) Name() string { return "h3" }

func (*Indexer) Cell(p geo.Point, res int) string {
	return h3.LatLngToCell(h3.NewLatLng(p.Lat, p.Lng), res).String()
}

func parse(cell string) h3.Cell { return h3.Cell(h3.IndexFromString(cell)) }

func (*Indexer) Parent(cell string, res int) string {
	c := parse(cell)
	if c.Resolution() <= res {
		return cell
	}
	return c.Parent(res).String()
}

func (*Indexer) Disk(cell string, k int) []string {
	cells := h3.GridDisk(parse(cell), k)
	out := make([]string, len(cells))
	for i, c := range cells {
		out[i] = c.String()
	}
	return out
}

func (*Indexer) Center(cell string) geo.Point {
	ll := h3.CellToLatLng(parse(cell))
	return geo.Point{Lat: ll.Lat, Lng: ll.Lng}
}

// Select returns the configured indexer: "h3" (default) or "hexgrid".
func Select(kind string, refLat float64) geo.Indexer {
	if kind == "hexgrid" {
		return geo.NewHexGrid(refLat)
	}
	return New()
}
