package dispatch

import (
	"context"
	"math"
	"testing"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/fleet"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/ids"
	"swiftdispatch/internal/orders"
	"swiftdispatch/internal/osrm"
)

var center = geo.Point{Lat: 21.15, Lng: 79.08}

type env struct {
	clk    *clock.Manual
	fleet  *fleet.Mem
	store  *orders.MemStore
	ix     geo.Indexer
	eng    *Engine
	cfg    Config
	ids    *ids.Seeded
	offers []OfferMessage
}

type recNotifier struct{ e *env }

func (r recNotifier) SendOffer(_ context.Context, m OfferMessage) error {
	r.e.offers = append(r.e.offers, m)
	return nil
}

func newEnv(strategy Strategy) *env {
	e := &env{clk: clock.NewManual(time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC)), ix: geo.NewHexGrid(21.15), ids: ids.NewSeeded(3)}
	e.fleet = fleet.NewMem(e.clk)
	e.store = orders.NewMemStore()
	e.cfg = DefaultConfig()
	e.cfg.Strategy = strategy
	e.eng = &Engine{
		Store: e.store, Drivers: e.fleet, Locker: e.fleet, Notifier: recNotifier{e},
		ETA:     osrm.NewETACache(osrm.NewSynthetic(geo.BBox{}), e.clk, 30*time.Second),
		Indexer: e.ix, Clock: e.clk, IDs: e.ids, Config: func() Config { return e.cfg },
	}
	return e
}

func (e *env) driver(id int64, p geo.Point, vt string) {
	e.fleet.Move(id, p, e.ix.Cell(p, geo.ResDriver), vt, "")
}

func (e *env) order(p geo.Point, vt string) orders.Order {
	now := e.clk.Now()
	o := orders.Order{ID: e.ids.New(), VehicleType: vt, Pickup: p, Dropoff: geo.Offset(p, 3000, 0),
		PickupCell: e.ix.Cell(p, geo.ResDriver), Status: orders.OrderSearching, CreatedAt: now, ExpiresAt: now.Add(2 * time.Minute)}
	if err := e.store.CreateOrder(context.Background(), o); err != nil {
		panic(err)
	}
	e.clk.Advance(time.Millisecond) // distinct created_at for FIFO
	return o
}

func TestCandidatesRingExpansionAndExclusion(t *testing.T) {
	e := newEnv(Hungarian)
	ctx := context.Background()
	// 5 drivers very close, 20 drivers ~2.5 km away (ring 3-4 at res 8)
	for i := int64(1); i <= 5; i++ {
		e.driver(i, geo.Offset(center, float64(i)*50, 0), "3W")
	}
	for i := int64(6); i <= 25; i++ {
		e.driver(i, geo.Offset(center, 0, 2500+float64(i)*10), "3W")
	}
	e.driver(99, center, "2W") // wrong vehicle type
	cell := e.ix.Cell(center, geo.ResDriver)
	c, err := Candidates(ctx, e.fleet, e.ix, "3W", center, cell, 10, 4, nil)
	if err != nil || len(c) != 10 {
		t.Fatalf("got %d candidates (%v)", len(c), err)
	}
	for i := 0; i < 5; i++ {
		if c[i].ID != int64(i+1) {
			t.Fatalf("nearest first, got %v", c[i].ID)
		}
	}
	for _, d := range c {
		if d.ID == 99 {
			t.Fatal("vehicle type filter")
		}
	}
	// with k limited to 1 only the close drivers are found
	c, _ = Candidates(ctx, e.fleet, e.ix, "3W", center, cell, 10, 1, nil)
	if len(c) != 5 {
		t.Fatalf("k=1 should find 5, got %d", len(c))
	}
	c, _ = Candidates(ctx, e.fleet, e.ix, "3W", center, cell, 10, 1, func(id int64) bool { return id == 3 })
	if len(c) != 4 {
		t.Fatal("exclusion")
	}
}

// The README "greedy pitfall": order A is created first; the nearest driver
// to A is also the only reasonable driver for B.
func pitfallBatch() *Batch {
	d1 := fleet.Driver{ID: 1, Pos: geo.Point{Lat: 21.150, Lng: 79.080}}
	d2 := fleet.Driver{ID: 2, Pos: geo.Point{Lat: 21.150, Lng: 79.070}}
	b := NewBatch([]BatchOrder{
		{ID: "A", Pickup: geo.Point{Lat: 21.150, Lng: 79.075}, Candidates: []fleet.Driver{d1, d2}},
		{ID: "B", Pickup: geo.Point{Lat: 21.150, Lng: 79.085}, Candidates: []fleet.Driver{d1, d2}},
	})
	// ETA[d][o]
	b.ETA = [][]float64{
		{60, 70},  // d1 is 60s from A, 70s from B
		{65, 600}, // d2 is 65s from A, 600s from B
	}
	return b
}

func TestGreedyPitfallHungarianWins(t *testing.T) {
	g := PlanGreedyETA(pitfallBatch(), 900)
	h := PlanHungarian(pitfallBatch(), 900)
	sum := func(ps []Pair) (s int) {
		for _, p := range ps {
			s += p.ETASeconds
		}
		return
	}
	if len(g) != 2 || sum(g) != 660 {
		t.Fatalf("greedy %+v", g)
	}
	if len(h) != 2 || sum(h) != 135 {
		t.Fatalf("hungarian %+v", h)
	}
	if h[0].OrderID != "A" || h[0].DriverID != 2 {
		t.Fatalf("hungarian should give A to d2: %+v", h)
	}
	// with a 5-minute cap greedy cannot serve B at all, hungarian still serves both
	if g := PlanGreedyETA(pitfallBatch(), 300); len(g) != 1 {
		t.Fatalf("capped greedy %+v", g)
	}
	if h := PlanHungarian(pitfallBatch(), 300); len(h) != 2 {
		t.Fatalf("capped hungarian %+v", h)
	}
}

func TestHungarianRespectsCandidatesAndCap(t *testing.T) {
	d1 := fleet.Driver{ID: 1}
	d2 := fleet.Driver{ID: 2}
	b := NewBatch([]BatchOrder{
		{ID: "A", Candidates: []fleet.Driver{d1}},
		{ID: "B", Candidates: []fleet.Driver{d2}},
	})
	b.ETA = [][]float64{{100, 1}, {math.Inf(1), 2000}}
	ps := PlanHungarian(b, 900)
	if len(ps) != 1 || ps[0].OrderID != "A" || ps[0].DriverID != 1 {
		t.Fatalf("got %+v (d1->B is not a candidate pair; d2->B exceeds the cap)", ps)
	}
	if ps := PlanGreedyHaversine(NewBatch(nil), 6.5); ps != nil {
		t.Fatal("empty")
	}
}

func TestEngineAcceptDeclineTimeout(t *testing.T) {
	for _, s := range Strategies {
		t.Run(string(s), func(t *testing.T) {
			e := newEnv(s)
			ctx := context.Background()
			e.driver(1, geo.Offset(center, 100, 0), "3W")
			e.driver(2, geo.Offset(center, 600, 0), "3W")
			o := e.order(center, "3W")
			if _, err := e.eng.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			if len(e.offers) != 1 || e.offers[0].DriverID != 1 || e.offers[0].OrderID != o.ID {
				t.Fatalf("offers %+v", e.offers)
			}
			if d, _ := e.fleet.Get(1); d.Status != fleet.Offered {
				t.Fatal("driver must be OFFERED")
			}
			// decline -> back to pool, driver 1 excluded, next tick offers driver 2
			if _, err := e.eng.HandleResponse(ctx, e.offers[0].OfferID, false); err != nil {
				t.Fatal(err)
			}
			if d, _ := e.fleet.Get(1); d.Status != fleet.Available {
				t.Fatal("decline must release driver")
			}
			e.clk.Advance(3 * time.Second)
			e.eng.Tick(ctx)
			if len(e.offers) != 2 || e.offers[1].DriverID != 2 {
				t.Fatalf("second offer %+v", e.offers)
			}
			// timeout -> driver 2 excluded too, nobody left
			e.clk.Advance(16 * time.Second)
			n, err := e.eng.SweepTimeouts(ctx)
			if err != nil || n != 1 {
				t.Fatalf("timeouts %d %v", n, err)
			}
			e.clk.Advance(3 * time.Second)
			e.eng.Tick(ctx)
			if len(e.offers) != 2 {
				t.Fatal("excluded drivers must not be offered again")
			}
			// a new driver appears and accepts
			e.driver(3, geo.Offset(center, 300, 300), "3W")
			e.clk.Advance(3 * time.Second)
			e.eng.Tick(ctx)
			if len(e.offers) != 3 || e.offers[2].DriverID != 3 {
				t.Fatalf("third offer %+v", e.offers)
			}
			trip, err := e.eng.HandleResponse(ctx, e.offers[2].OfferID, true)
			if err != nil || trip == nil || trip.DriverID != 3 || trip.Strategy != string(s) {
				t.Fatalf("accept %+v %v", trip, err)
			}
			if d, _ := e.fleet.Get(3); d.Status != fleet.OnTrip {
				t.Fatal("driver must be ON_TRIP")
			}
			if got, _ := e.store.GetOrder(ctx, o.ID); got.Status != orders.OrderAssigned {
				t.Fatalf("order %s", got.Status)
			}
			// a late accept of the timed-out offer must fail and not create a second trip
			if _, err := e.eng.HandleResponse(ctx, e.offers[1].OfferID, true); err == nil {
				t.Fatal("late accept must fail")
			}
		})
	}
}

func TestHungarianBatchWindowAndNoDoubleOffers(t *testing.T) {
	e := newEnv(Hungarian)
	ctx := context.Background()
	for i := int64(1); i <= 3; i++ {
		e.driver(i, geo.Offset(center, float64(i)*200, 0), "2W")
	}
	e.order(center, "2W")
	st, _ := e.eng.Tick(ctx)
	if len(st) != 1 || st[0].Offers != 1 {
		t.Fatalf("first batch %+v", st)
	}
	// new orders arrive within the window: no batch yet
	e.order(geo.Offset(center, 50, 50), "2W")
	e.order(geo.Offset(center, -50, 50), "2W")
	e.clk.Advance(time.Second)
	if st, _ := e.eng.Tick(ctx); len(st) != 0 {
		t.Fatalf("batch ran inside the window: %+v", st)
	}
	e.clk.Advance(time.Second)
	st, _ = e.eng.Tick(ctx)
	if len(st) != 1 || st[0].Offers != 2 || st[0].Orders != 2 {
		t.Fatalf("second batch %+v", st)
	}
	seen := map[int64]bool{}
	for _, m := range e.offers {
		if seen[m.DriverID] {
			t.Fatalf("driver %d offered twice", m.DriverID)
		}
		seen[m.DriverID] = true
	}
	// more orders than drivers: nothing left
	e.order(center, "2W")
	e.clk.Advance(2 * time.Second)
	if st, _ := e.eng.Tick(ctx); len(st) != 1 || st[0].Offers != 0 {
		t.Fatalf("no free drivers expected: %+v", st)
	}
}

func TestZoneOwnership(t *testing.T) {
	e := newEnv(GreedyETA)
	e.driver(1, center, "3W")
	e.order(center, "3W")
	e.eng.OwnsZone = func(string) bool { return false }
	e.eng.Tick(context.Background())
	if len(e.offers) != 0 {
		t.Fatal("instance without the zone lease must not dispatch")
	}
	e.eng.OwnsZone = func(string) bool { return true }
	e.eng.Tick(context.Background())
	if len(e.offers) != 1 {
		t.Fatal("owner must dispatch")
	}
	if _, err := ParseStrategy("nope"); err == nil {
		t.Fatal("parse")
	}
}
