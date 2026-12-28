// Package geo holds plain geometry helpers: points, haversine distance,
// polyline decoding, interpolation along a path and the spatial Indexer
// abstraction (implemented with Uber H3 in internal/h3index and with a
// dependency-free hex grid here for tests and offline runs).
package geo

import (
	"math"
	"math/rand"
)

const earthRadiusMeters = 6371008.8

// Point is a WGS84 coordinate.
type Point struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

func toRad(d float64) float64 { return d * math.Pi / 180 }

// HaversineMeters is the great-circle distance between a and b.
func HaversineMeters(a, b Point) float64 {
	dLat := toRad(b.Lat - a.Lat)
	dLng := toRad(b.Lng - a.Lng)
	s := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(toRad(a.Lat))*math.Cos(toRad(b.Lat))*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 2 * earthRadiusMeters * math.Asin(math.Min(1, math.Sqrt(s)))
}

// Lerp returns the point fraction f (0..1) of the way from a to b.
// Linear interpolation in lat/lng is accurate enough for road segments
// that are at most a few hundred meters long.
func Lerp(a, b Point, f float64) Point {
	return Point{Lat: a.Lat + (b.Lat-a.Lat)*f, Lng: a.Lng + (b.Lng-a.Lng)*f}
}

// Offset moves p by dxMeters east and dyMeters north (small distances).
func Offset(p Point, dxMeters, dyMeters float64) Point {
	dLat := dyMeters / earthRadiusMeters * 180 / math.Pi
	dLng := dxMeters / (earthRadiusMeters * math.Cos(toRad(p.Lat))) * 180 / math.Pi
	return Point{Lat: p.Lat + dLat, Lng: p.Lng + dLng}
}

// BBox is a lon/lat bounding box (minLng,minLat,maxLng,maxLat).
type BBox struct {
	MinLng, MinLat, MaxLng, MaxLat float64
}

// NagpurBBox is the default city box from docs/PHASES.md.
var NagpurBBox = BBox{MinLng: 78.95, MinLat: 21.05, MaxLng: 79.20, MaxLat: 21.25}

func (b BBox) Contains(p Point) bool {
	return p.Lat >= b.MinLat && p.Lat <= b.MaxLat && p.Lng >= b.MinLng && p.Lng <= b.MaxLng
}

func (b BBox) Center() Point {
	return Point{Lat: (b.MinLat + b.MaxLat) / 2, Lng: (b.MinLng + b.MaxLng) / 2}
}

// Clamp forces p inside the box.
func (b BBox) Clamp(p Point) Point {
	p.Lat = math.Max(b.MinLat, math.Min(b.MaxLat, p.Lat))
	p.Lng = math.Max(b.MinLng, math.Min(b.MaxLng, p.Lng))
	return p
}

// Random returns a uniformly random point in the box using rng.
func (b BBox) Random(rng *rand.Rand) Point {
	return Point{
		Lat: b.MinLat + rng.Float64()*(b.MaxLat-b.MinLat),
		Lng: b.MinLng + rng.Float64()*(b.MaxLng-b.MinLng),
	}
}
