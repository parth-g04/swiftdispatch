package dispatch

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/fleet"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/ids"
	"swiftdispatch/internal/orders"
)

// LockGrace is added to the offer TTL for the driver lock.
const LockGrace = 10 * time.Second

// Config can be changed at runtime (PUT /v1/config/dispatch).
type Config struct {
	Strategy           Strategy      `json:"strategy"`
	BatchWindow        time.Duration `json:"-"`
	MaxPickupETA       time.Duration `json:"-"`
	CandidatesPerOrder int           `json:"-"`
	MaxRings           int           `json:"-"`
	OfferTTL           time.Duration `json:"-"`
	HaversineSpeedMps  float64       `json:"-"`
}

func DefaultConfig() Config {
	return Config{
		Strategy: Hungarian, BatchWindow: 2 * time.Second, MaxPickupETA: 15 * time.Minute,
		CandidatesPerOrder: 10, MaxRings: 4, OfferTTL: 15 * time.Second, HaversineSpeedMps: 6.5,
	}
}

// ETAProvider is satisfied by *osrm.ETACache.
type ETAProvider interface {
	Matrix(ctx context.Context, src []geo.Point, srcCells []string, dst []geo.Point, dstCells []string) ([][]float64, error)
}

// OfferMessage is pushed to the driver app.
type OfferMessage struct {
	Type       string    `json:"type"` // "offer"
	OfferID    string    `json:"offer_id"`
	OrderID    string    `json:"order_id"`
	DriverID   int64     `json:"driver_id"`
	Pickup     geo.Point `json:"pickup"`
	Dropoff    geo.Point `json:"dropoff"`
	ETASeconds int       `json:"eta_s"`
	FarePaise  int64     `json:"fare"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type Notifier interface {
	SendOffer(ctx context.Context, m OfferMessage) error
}

// BatchStats is reported for every zone batch (metrics + tests).
type BatchStats struct {
	Zone       string
	Strategy   Strategy
	Orders     int
	Drivers    int
	Pairs      int
	Offers     int
	SolverTime time.Duration
	ETATime    time.Duration
}

// Engine runs the dispatch loop. One Engine per dispatch-svc instance; the
// offline simulator embeds one too.
type Engine struct {
	Store    orders.Store
	Drivers  fleet.Index
	Locker   fleet.Locker
	Notifier Notifier
	ETA      ETAProvider
	Indexer  geo.Indexer
	Clock    clock.Clock
	IDs      ids.Generator
	// Config returns the current configuration (hot-reloadable).
	Config func() Config
	// OwnsZone limits this instance to zones it holds a lease for
	// (Phase 8). nil = all zones.
	OwnsZone func(zone string) bool
	// OnBatch is an optional metrics hook.
	OnBatch func(BatchStats)
	// OnAssigned is called after a successful accept (trip created).
	OnAssigned func(orders.Trip)

	mu      sync.Mutex
	lastRun map[string]time.Time
}

func (e *Engine) cfg() Config {
	if e.Config == nil {
		return DefaultConfig()
	}
	return e.Config()
}

// Tick runs one dispatch round. Greedy strategies plan every tick; the
// Hungarian strategy only plans a zone once per BatchWindow so that orders
// accumulate and the solver has choices.
func (e *Engine) Tick(ctx context.Context) ([]BatchStats, error) {
	cfg := e.cfg()
	now := e.Clock.Now()
	open, err := e.Store.ListSearching(ctx, 5000)
	if err != nil {
		return nil, err
	}
	byZone := map[string][]orders.Order{}
	var zones []string
	for _, o := range open {
		if !now.Before(o.ExpiresAt) {
			continue // the expiry job will close it
		}
		z := e.Indexer.Parent(o.PickupCell, geo.ResZone)
		if e.OwnsZone != nil && !e.OwnsZone(z) {
			continue
		}
		if _, ok := byZone[z]; !ok {
			zones = append(zones, z)
		}
		byZone[z] = append(byZone[z], o)
	}
	sort.Strings(zones)

	e.mu.Lock()
	if e.lastRun == nil {
		e.lastRun = map[string]time.Time{}
	}
	var due []string
	for _, z := range zones {
		last, ok := e.lastRun[z]
		if cfg.Strategy != Hungarian || !ok || now.Sub(last) >= cfg.BatchWindow {
			due = append(due, z)
			e.lastRun[z] = now
		}
	}
	e.mu.Unlock()

	taken := map[int64]bool{} // a driver gets at most one offer per tick across zones
	var stats []BatchStats
	for _, z := range due {
		st, err := e.runZone(ctx, cfg, z, byZone[z], taken)
		if err != nil {
			return stats, err
		}
		stats = append(stats, st)
		if e.OnBatch != nil {
			e.OnBatch(st)
		}
	}
	return stats, nil
}

func (e *Engine) runZone(ctx context.Context, cfg Config, zone string, zoneOrders []orders.Order, taken map[int64]bool) (BatchStats, error) {
	st := BatchStats{Zone: zone, Strategy: cfg.Strategy, Orders: len(zoneOrders)}
	batch := make([]BatchOrder, 0, len(zoneOrders))
	byID := map[string]orders.Order{}
	for _, o := range zoneOrders {
		o := o
		cands, err := Candidates(ctx, e.Drivers, e.Indexer, o.VehicleType, o.Pickup, o.PickupCell,
			cfg.CandidatesPerOrder, cfg.MaxRings, func(id int64) bool { return taken[id] || o.Excludes(id) })
		if err != nil {
			return st, err
		}
		if len(cands) == 0 {
			continue
		}
		batch = append(batch, BatchOrder{ID: o.ID, Pickup: o.Pickup, Cell: o.PickupCell, Candidates: cands})
		byID[o.ID] = o
	}
	if len(batch) == 0 {
		return st, nil
	}
	b := NewBatch(batch)
	st.Drivers = len(b.Drivers)
	if cfg.Strategy.UsesETA() {
		t0 := time.Now()
		src := make([]geo.Point, len(b.Drivers))
		srcCells := make([]string, len(b.Drivers))
		for i, d := range b.Drivers {
			src[i], srcCells[i] = d.Pos, d.Cell
		}
		dst := make([]geo.Point, len(b.Orders))
		dstCells := make([]string, len(b.Orders))
		for j, o := range b.Orders {
			dst[j], dstCells[j] = o.Pickup, o.Cell
		}
		m, err := e.ETA.Matrix(ctx, src, srcCells, dst, dstCells)
		if err != nil {
			return st, err
		}
		b.ETA = m
		st.ETATime = time.Since(t0)
	}
	t0 := time.Now()
	var pairs []Pair
	maxETA := cfg.MaxPickupETA.Seconds()
	switch cfg.Strategy {
	case GreedyHaversine:
		pairs = PlanGreedyHaversine(b, cfg.HaversineSpeedMps)
	case GreedyETA:
		pairs = PlanGreedyETA(b, maxETA)
	default:
		pairs = PlanHungarian(b, maxETA)
	}
	st.SolverTime = time.Since(t0)
	st.Pairs = len(pairs)

	for _, p := range pairs {
		if taken[p.DriverID] {
			continue
		}
		ok, err := e.offer(ctx, cfg, byID[p.OrderID], p)
		if err != nil {
			return st, err
		}
		if ok {
			taken[p.DriverID] = true
			st.Offers++
		}
	}
	return st, nil
}

// offer runs the offer flow for one planned pair. Returns false (no error)
// when the pair lost a race (driver locked elsewhere, order changed).
func (e *Engine) offer(ctx context.Context, cfg Config, o orders.Order, p Pair) (bool, error) {
	now := e.Clock.Now()
	// The lock outlives the offer by a grace period so that the timeout
	// sweep (not lock expiry) is what normally frees the driver.
	locked, err := e.Locker.LockForOffer(ctx, p.DriverID, o.ID, cfg.OfferTTL+LockGrace)
	if err != nil || !locked {
		return false, err
	}
	of := orders.Offer{ID: e.IDs.New(), OrderID: o.ID, DriverID: p.DriverID, Status: orders.OfferPending, ETASeconds: p.ETASeconds, CreatedAt: now}
	if _, err := e.Store.OfferOrder(ctx, o.ID, o.Version, of); err != nil {
		_ = e.Locker.Release(ctx, p.DriverID, o.ID)
		if errors.Is(err, orders.ErrConflict) || errors.Is(err, orders.ErrIllegalTransition) {
			return false, nil
		}
		return false, err
	}
	if e.Notifier != nil {
		msg := OfferMessage{Type: "offer", OfferID: of.ID, OrderID: o.ID, DriverID: p.DriverID, Pickup: o.Pickup,
			Dropoff: o.Dropoff, ETASeconds: p.ETASeconds, FarePaise: o.QuotedFarePaise, ExpiresAt: now.Add(cfg.OfferTTL)}
		if err := e.Notifier.SendOffer(ctx, msg); err != nil {
			// The driver never saw it; the timeout sweep will requeue it.
			return true, nil
		}
	}
	return true, nil
}

// HandleResponse processes a driver's accept/decline.
func (e *Engine) HandleResponse(ctx context.Context, offerID string, accept bool) (*orders.Trip, error) {
	of, err := e.Store.GetOffer(ctx, offerID)
	if err != nil {
		return nil, err
	}
	now := e.Clock.Now()
	if accept {
		trip, _, err := e.Store.AcceptOffer(ctx, orders.AcceptParams{OfferID: offerID, TripID: e.IDs.New(), Strategy: string(e.cfg().Strategy), Now: now})
		if err != nil {
			// e.g. offer already timed out or order cancelled. If another
			// dispatcher instance already accepted this very offer (duplicate
			// delivery on the bus) the driver must not be released.
			if cur, gerr := e.Store.GetOffer(ctx, offerID); gerr == nil && cur.Status == orders.OfferAccepted {
				return nil, err
			}
			_ = e.Locker.Release(ctx, of.DriverID, of.OrderID)
			return nil, err
		}
		if err := e.Locker.StartTrip(ctx, of.DriverID, of.OrderID); err != nil {
			return &trip, err
		}
		if e.OnAssigned != nil {
			e.OnAssigned(trip)
		}
		return &trip, nil
	}
	if _, _, err := e.Store.RejectOffer(ctx, offerID, orders.OfferDeclined, now); err != nil && !errors.Is(err, orders.ErrConflict) {
		return nil, err
	}
	return nil, e.Locker.Release(ctx, of.DriverID, of.OrderID)
}

// SweepTimeouts closes PENDING offers older than OfferTTL as TIMEOUT and
// returns the drivers to the pool. Returns the number of timeouts.
func (e *Engine) SweepTimeouts(ctx context.Context) (int, error) {
	cfg := e.cfg()
	now := e.Clock.Now()
	pending, err := e.Store.PendingOffersBefore(ctx, now.Add(-cfg.OfferTTL))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, of := range pending {
		if _, _, err := e.Store.RejectOffer(ctx, of.ID, orders.OfferTimeout, now); err != nil {
			if errors.Is(err, orders.ErrConflict) {
				continue
			}
			return n, err
		}
		_ = e.Locker.Release(ctx, of.DriverID, of.OrderID)
		n++
	}
	return n, nil
}
