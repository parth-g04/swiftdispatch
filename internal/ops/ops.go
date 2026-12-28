// Package ops builds the frames the live operations map receives over
// WebSocket: a full snapshot on connect, then 1 Hz deltas containing only
// drivers whose position or status changed. Driver data is columnar
// (parallel arrays) so the browser can copy it straight into typed arrays
// for deck.gl binary attributes.
package ops

import (
	"math"
	"sort"

	"swiftdispatch/internal/fleet"
	"swiftdispatch/internal/pricing"
)

// Status codes sent to the browser.
const (
	StAvailable uint8 = 0
	StOffered   uint8 = 1
	StOnTrip    uint8 = 2
	StOffline   uint8 = 3
)

func StatusCode(s fleet.Status) uint8 {
	switch s {
	case fleet.Available:
		return StAvailable
	case fleet.Offered:
		return StOffered
	case fleet.OnTrip:
		return StOnTrip
	default:
		return StOffline
	}
}

type DriverPos struct {
	ID     int64
	Lng    float32
	Lat    float32
	Status uint8
}

// Columns is the columnar driver encoding.
type Columns struct {
	ID  []int64   `json:"id"`
	Lng []float32 `json:"lng"`
	Lat []float32 `json:"lat"`
	S   []uint8   `json:"s"`
}

func (c *Columns) add(d DriverPos) {
	c.ID = append(c.ID, d.ID)
	c.Lng = append(c.Lng, d.Lng)
	c.Lat = append(c.Lat, d.Lat)
	c.S = append(c.S, d.Status)
}

// MarshalJSON keeps []uint8 as a number array (encoding/json would base64 it).
func (c Columns) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 32+len(c.ID)*40)
	b = append(b, `{"id":[`...)
	for i, v := range c.ID {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendInt(b, v)
	}
	b = append(b, `],"lng":[`...)
	for i, v := range c.Lng {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendFloat(b, v)
	}
	b = append(b, `],"lat":[`...)
	for i, v := range c.Lat {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendFloat(b, v)
	}
	b = append(b, `],"s":[`...)
	for i, v := range c.S {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendInt(b, int64(v))
	}
	return append(b, "]}"...), nil
}

func appendInt(b []byte, v int64) []byte {
	if v == 0 {
		return append(b, '0')
	}
	if v < 0 {
		b = append(b, '-')
		v = -v
	}
	var tmp [20]byte
	i := len(tmp)
	for v > 0 {
		i--
		tmp[i] = byte('0' + v%10)
		v /= 10
	}
	return append(b, tmp[i:]...)
}

// appendFloat writes v with 5 decimals (~1 m), enough for a city map.
func appendFloat(b []byte, v float32) []byte {
	x := math.Round(float64(v) * 1e5)
	neg := x < 0
	if neg {
		x = -x
		b = append(b, '-')
	}
	n := int64(x)
	b = appendInt(b, n/100000)
	frac := n % 100000
	b = append(b, '.')
	var tmp [5]byte
	for i := 4; i >= 0; i-- {
		tmp[i] = byte('0' + frac%10)
		frac /= 10
	}
	return append(b, tmp[:]...)
}

type Order struct {
	ID     string  `json:"id"`
	Lng    float64 `json:"lng"`
	Lat    float64 `json:"lat"`
	Status string  `json:"status"`
	VT     string  `json:"vt"`
}

type Arc struct {
	OrderID  string     `json:"order_id"`
	DriverID int64      `json:"driver_id"`
	From     [2]float64 `json:"from"` // [lng, lat] driver
	To       [2]float64 `json:"to"`   // [lng, lat] pickup
	ETA      int        `json:"eta_s"`
	AtMs     int64      `json:"at"` // assignment time, unix ms
}

type KPI struct {
	OpenOrders       int            `json:"open_orders"`
	AvailableDrivers int            `json:"available_drivers"`
	OnlineDrivers    int            `json:"online_drivers"`
	OnTripDrivers    int            `json:"on_trip_drivers"`
	MatchRate        float64        `json:"match_rate"`
	AvgPickupETAS    float64        `json:"avg_eta_s"`
	P90PickupETAS    float64        `json:"p90_eta_s"`
	OrdersLast15m    int            `json:"orders_15m"`
	ByVehicle        map[string]int `json:"available_by_vehicle"`
}

type Config struct {
	Strategy      string `json:"strategy"`
	BatchWindowMs int    `json:"batch_window_ms"`
}

type Frame struct {
	Type    string                   `json:"type"` // snapshot | delta
	TS      int64                    `json:"ts"`
	Drivers Columns                  `json:"drivers"`
	Removed []int64                  `json:"removed"`
	Orders  []Order                  `json:"orders"`
	Arcs    []Arc                    `json:"arcs"`
	Surge   []pricing.CellMultiplier `json:"surge"`
	KPI     KPI                      `json:"kpi"`
	Config  Config                   `json:"config"`
	Total   int                      `json:"total_drivers"` // drivers the client should have after applying
}

// World is what the gateway computes once per second for all clients.
type World struct {
	TS      int64
	Drivers []DriverPos // sorted by id, sampled
	Orders  []Order
	Arcs    []Arc
	Surge   []pricing.CellMultiplier
	KPI     KPI
	Config  Config
}

// Sample keeps at most max drivers using a deterministic id-based stride so
// the same drivers stay visible from frame to frame.
func Sample(all []DriverPos, max int) []DriverPos {
	if max <= 0 || len(all) <= max {
		return all
	}
	stride := int64(math.Ceil(float64(len(all)) / float64(max)))
	out := make([]DriverPos, 0, max)
	for _, d := range all {
		if d.ID%stride == 0 {
			out = append(out, d)
		}
	}
	return out
}

// Client tracks what one browser already has.
type Client struct {
	last map[int64]DriverPos
}

func NewClient() *Client { return &Client{} }

// Next returns the frame for this client: a snapshot first, deltas after.
func (c *Client) Next(w *World) Frame {
	f := Frame{TS: w.TS, Orders: w.Orders, Arcs: w.Arcs, Surge: w.Surge, KPI: w.KPI, Config: w.Config, Total: len(w.Drivers)}
	if f.Orders == nil {
		f.Orders = []Order{}
	}
	if f.Arcs == nil {
		f.Arcs = []Arc{}
	}
	if f.Surge == nil {
		f.Surge = []pricing.CellMultiplier{}
	}
	f.Removed = []int64{}
	if c.last == nil {
		f.Type = "snapshot"
		c.last = make(map[int64]DriverPos, len(w.Drivers))
		for _, d := range w.Drivers {
			f.Drivers.add(d)
			c.last[d.ID] = d
		}
		return f
	}
	f.Type = "delta"
	seen := make(map[int64]bool, len(w.Drivers))
	for _, d := range w.Drivers {
		seen[d.ID] = true
		if prev, ok := c.last[d.ID]; !ok || prev != d {
			f.Drivers.add(d)
			c.last[d.ID] = d
		}
	}
	for id := range c.last {
		if !seen[id] {
			f.Removed = append(f.Removed, id)
			delete(c.last, id)
		}
	}
	sort.Slice(f.Removed, func(i, j int) bool { return f.Removed[i] < f.Removed[j] })
	return f
}
