// Package osrm is a small client for the OSRM HTTP API (route, table,
// nearest) plus a deterministic synthetic router used when no OSRM server is
// available (unit tests, offline experiments in CI).
package osrm

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"swiftdispatch/internal/geo"
)

// Route is a driving route between two points.
type Route struct {
	DistanceMeters  float64
	DurationSeconds float64
	Geometry        []geo.Point
}

// Router is what the rest of the system needs from a routing engine.
type Router interface {
	Route(ctx context.Context, from, to geo.Point) (Route, error)
	// Table returns durations[i][j] in seconds from sources[i] to
	// destinations[j]; unreachable pairs are +Inf.
	Table(ctx context.Context, sources, destinations []geo.Point) ([][]float64, error)
	Nearest(ctx context.Context, p geo.Point) (geo.Point, error)
}

// Client talks to osrm-routed.
type Client struct {
	BaseURL string // e.g. http://localhost:5000
	Profile string // "driving"
	HTTP    *http.Client
	// MaxTableCoords must not exceed osrm-routed --max-table-size.
	MaxTableCoords int
	// Observe, if set, is called with the operation name and latency
	// (wired to the sd_osrm_seconds histogram).
	Observe func(op string, d time.Duration)
}

func NewClient(baseURL string) *Client {
	return &Client{
		BaseURL:        strings.TrimRight(baseURL, "/"),
		Profile:        "driving",
		HTTP:           &http.Client{Timeout: 10 * time.Second},
		MaxTableCoords: 1000,
	}
}

func coordList(pts []geo.Point) string {
	var b strings.Builder
	for i, p := range pts {
		if i > 0 {
			b.WriteByte(';')
		}
		b.WriteString(strconv.FormatFloat(p.Lng, 'f', 6, 64))
		b.WriteByte(',')
		b.WriteString(strconv.FormatFloat(p.Lat, 'f', 6, 64))
	}
	return b.String()
}

func (c *Client) get(ctx context.Context, op, path string, q url.Values, out any) error {
	start := time.Now()
	defer func() {
		if c.Observe != nil {
			c.Observe(op, time.Since(start))
		}
	}()
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("osrm %s: %w", op, err)
	}
	defer resp.Body.Close()
	var env struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	dec := json.NewDecoder(resp.Body)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("osrm %s: decode: %w (http %d)", op, err, resp.StatusCode)
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if env.Code != "Ok" {
		return fmt.Errorf("osrm %s: %s: %s", op, env.Code, env.Message)
	}
	return json.Unmarshal(raw, out)
}

func (c *Client) Route(ctx context.Context, from, to geo.Point) (Route, error) {
	var r struct {
		Routes []struct {
			Distance float64 `json:"distance"`
			Duration float64 `json:"duration"`
			Geometry string  `json:"geometry"`
		} `json:"routes"`
	}
	q := url.Values{"overview": {"full"}, "geometries": {"polyline6"}}
	if err := c.get(ctx, "route", "/route/v1/"+c.Profile+"/"+coordList([]geo.Point{from, to}), q, &r); err != nil {
		return Route{}, err
	}
	if len(r.Routes) == 0 {
		return Route{}, fmt.Errorf("osrm route: no route")
	}
	pts, err := geo.DecodePolyline(r.Routes[0].Geometry, 6)
	if err != nil {
		return Route{}, err
	}
	return Route{DistanceMeters: r.Routes[0].Distance, DurationSeconds: r.Routes[0].Duration, Geometry: pts}, nil
}

func (c *Client) Table(ctx context.Context, sources, dests []geo.Point) ([][]float64, error) {
	out := make([][]float64, len(sources))
	if len(sources) == 0 || len(dests) == 0 {
		for i := range out {
			out[i] = make([]float64, len(dests))
		}
		return out, nil
	}
	// Normally a single call. Only if the batch exceeds the server limit we
	// split the sources into chunks (still O(batch/limit) calls, never N+1).
	maxSrc := len(sources)
	if c.MaxTableCoords > 0 && len(sources)+len(dests) > c.MaxTableCoords {
		maxSrc = c.MaxTableCoords - len(dests)
		if maxSrc < 1 {
			return nil, fmt.Errorf("osrm table: %d destinations exceed max table size %d", len(dests), c.MaxTableCoords)
		}
	}
	for start := 0; start < len(sources); start += maxSrc {
		end := min(start+maxSrc, len(sources))
		rows, err := c.table(ctx, sources[start:end], dests)
		if err != nil {
			return nil, err
		}
		copy(out[start:end], rows)
	}
	return out, nil
}

func (c *Client) table(ctx context.Context, sources, dests []geo.Point) ([][]float64, error) {
	all := append(append([]geo.Point{}, sources...), dests...)
	src := make([]string, len(sources))
	for i := range sources {
		src[i] = strconv.Itoa(i)
	}
	dst := make([]string, len(dests))
	for j := range dests {
		dst[j] = strconv.Itoa(len(sources) + j)
	}
	q := url.Values{
		"sources":      {strings.Join(src, ";")},
		"destinations": {strings.Join(dst, ";")},
		"annotations":  {"duration"},
	}
	var r struct {
		Durations [][]*float64 `json:"durations"`
	}
	if err := c.get(ctx, "table", "/table/v1/"+c.Profile+"/"+coordList(all), q, &r); err != nil {
		return nil, err
	}
	if len(r.Durations) != len(sources) {
		return nil, fmt.Errorf("osrm table: got %d rows, want %d", len(r.Durations), len(sources))
	}
	out := make([][]float64, len(sources))
	for i, row := range r.Durations {
		out[i] = make([]float64, len(dests))
		for j := range dests {
			if j < len(row) && row[j] != nil {
				out[i][j] = *row[j]
			} else {
				out[i][j] = math.Inf(1)
			}
		}
	}
	return out, nil
}

func (c *Client) Nearest(ctx context.Context, p geo.Point) (geo.Point, error) {
	var r struct {
		Waypoints []struct {
			Location [2]float64 `json:"location"` // [lng, lat]
		} `json:"waypoints"`
	}
	if err := c.get(ctx, "nearest", "/nearest/v1/"+c.Profile+"/"+coordList([]geo.Point{p}), url.Values{"number": {"1"}}, &r); err != nil {
		return geo.Point{}, err
	}
	if len(r.Waypoints) == 0 {
		return geo.Point{}, fmt.Errorf("osrm nearest: no waypoint")
	}
	return geo.Point{Lat: r.Waypoints[0].Location[1], Lng: r.Waypoints[0].Location[0]}, nil
}

// Synthetic is a deterministic stand-in for OSRM: routes go north/south
// first, then east/west ("Manhattan" L-shape), at a constant speed. Route
// and Table agree exactly, so ETAs are self-consistent.
type Synthetic struct {
	SpeedMps float64 // free-flow driving speed, e.g. 6.5 m/s ≈ 23 km/h
	BBox     geo.BBox
}

func NewSynthetic(bbox geo.BBox) *Synthetic { return &Synthetic{SpeedMps: 6.5, BBox: bbox} }

func (s *Synthetic) path(from, to geo.Point) []geo.Point {
	corner := geo.Point{Lat: to.Lat, Lng: from.Lng}
	return []geo.Point{from, corner, to}
}

func (s *Synthetic) distance(from, to geo.Point) float64 {
	corner := geo.Point{Lat: to.Lat, Lng: from.Lng}
	return geo.HaversineMeters(from, corner) + geo.HaversineMeters(corner, to)
}

func (s *Synthetic) Route(_ context.Context, from, to geo.Point) (Route, error) {
	pts := s.path(from, to)
	p := geo.NewPath(pts)
	return Route{DistanceMeters: p.LengthMeters(), DurationSeconds: p.LengthMeters() / s.SpeedMps, Geometry: pts}, nil
}

func (s *Synthetic) Table(_ context.Context, sources, dests []geo.Point) ([][]float64, error) {
	out := make([][]float64, len(sources))
	for i, a := range sources {
		out[i] = make([]float64, len(dests))
		for j, b := range dests {
			out[i][j] = s.distance(a, b) / s.SpeedMps
		}
	}
	return out, nil
}

func (s *Synthetic) Nearest(_ context.Context, p geo.Point) (geo.Point, error) {
	if s.BBox == (geo.BBox{}) {
		return p, nil
	}
	return s.BBox.Clamp(p), nil
}
