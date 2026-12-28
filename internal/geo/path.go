package geo

import (
	"errors"
	"sort"
)

// DecodePolyline decodes a Google encoded polyline. OSRM returns precision 5
// for geometries=polyline and precision 6 for geometries=polyline6.
func DecodePolyline(s string, precision int) ([]Point, error) {
	factor := 1.0
	for i := 0; i < precision; i++ {
		factor *= 10
	}
	var pts []Point
	var lat, lng int64
	i := 0
	next := func() (int64, error) {
		var result int64
		var shift uint
		for {
			if i >= len(s) {
				return 0, errors.New("polyline: truncated input")
			}
			b := int64(s[i]) - 63
			i++
			result |= (b & 0x1f) << shift
			shift += 5
			if b < 0x20 {
				break
			}
		}
		if result&1 != 0 {
			return ^(result >> 1), nil
		}
		return result >> 1, nil
	}
	for i < len(s) {
		dLat, err := next()
		if err != nil {
			return nil, err
		}
		dLng, err := next()
		if err != nil {
			return nil, err
		}
		lat += dLat
		lng += dLng
		pts = append(pts, Point{Lat: float64(lat) / factor, Lng: float64(lng) / factor})
	}
	return pts, nil
}

// EncodePolyline is the inverse of DecodePolyline (used by tests and the
// synthetic router).
func EncodePolyline(pts []Point, precision int) string {
	factor := 1.0
	for i := 0; i < precision; i++ {
		factor *= 10
	}
	var out []byte
	enc := func(v int64) {
		v <<= 1
		if v < 0 {
			v = ^v
		}
		for v >= 0x20 {
			out = append(out, byte((0x20|(v&0x1f))+63))
			v >>= 5
		}
		out = append(out, byte(v+63))
	}
	var pLat, pLng int64
	for _, p := range pts {
		lat := int64(roundHalfAway(p.Lat * factor))
		lng := int64(roundHalfAway(p.Lng * factor))
		enc(lat - pLat)
		enc(lng - pLng)
		pLat, pLng = lat, lng
	}
	return string(out)
}

func roundHalfAway(x float64) float64 {
	if x < 0 {
		return -float64(int64(-x + 0.5))
	}
	return float64(int64(x + 0.5))
}

// Path is a polyline with precomputed cumulative distances so that the
// position after travelling d meters can be found in O(log n).
type Path struct {
	Points []Point
	cum    []float64 // cum[i] = distance from Points[0] to Points[i]
}

func NewPath(pts []Point) *Path {
	p := &Path{Points: pts, cum: make([]float64, len(pts))}
	for i := 1; i < len(pts); i++ {
		p.cum[i] = p.cum[i-1] + HaversineMeters(pts[i-1], pts[i])
	}
	return p
}

// LengthMeters is the total length of the path.
func (p *Path) LengthMeters() float64 {
	if len(p.cum) == 0 {
		return 0
	}
	return p.cum[len(p.cum)-1]
}

// PositionAt returns the point reached after travelling distanceMeters along
// the path (clamped to the ends) and the heading segment index.
func (p *Path) PositionAt(distanceMeters float64) Point {
	n := len(p.Points)
	switch {
	case n == 0:
		return Point{}
	case n == 1 || distanceMeters <= 0:
		return p.Points[0]
	case distanceMeters >= p.LengthMeters():
		return p.Points[n-1]
	}
	// first index whose cumulative distance is >= d
	i := sort.SearchFloat64s(p.cum, distanceMeters)
	if i == 0 {
		return p.Points[0]
	}
	segLen := p.cum[i] - p.cum[i-1]
	if segLen <= 0 {
		return p.Points[i]
	}
	f := (distanceMeters - p.cum[i-1]) / segLen
	return Lerp(p.Points[i-1], p.Points[i], f)
}
