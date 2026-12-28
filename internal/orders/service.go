package orders

import (
	"context"
	"fmt"
	"sync"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/ids"
	"swiftdispatch/internal/osrm"
	"swiftdispatch/internal/pricing"
)

// StoredQuote is what POST /v1/quotes returns and what POST /v1/orders
// redeems. Valid for QuoteTTL (2 minutes).
type StoredQuote struct {
	ID              string        `json:"quote_id"`
	Pickup          geo.Point     `json:"pickup"`
	Dropoff         geo.Point     `json:"dropoff"`
	PickupCell      string        `json:"pickup_cell"`
	SurgeCell       string        `json:"surge_cell"`
	SurgeMultiplier float64       `json:"surge_multiplier"`
	Fare            pricing.Quote `json:"fare"`
	CreatedAt       time.Time     `json:"created_at"`
	ExpiresAt       time.Time     `json:"expires_at"`
}

// QuoteStore keeps quotes until they expire (Redis with TTL in production).
type QuoteStore interface {
	PutQuote(ctx context.Context, q StoredQuote, ttl time.Duration) error
	// TakeQuote returns and deletes the quote (a quote is redeemable once).
	TakeQuote(ctx context.Context, id string) (StoredQuote, error)
}

// SurgeSource returns the current multiplier for an H3 res-7 cell.
type SurgeSource interface {
	Multiplier(ctx context.Context, cell7 string) (float64, error)
}

// FixedSurge is used before Phase 6 and in tests.
type FixedSurge float64

func (f FixedSurge) Multiplier(context.Context, string) (float64, error) { return float64(f), nil }

type QuoteRequest struct {
	Pickup      geo.Point `json:"pickup"`
	Dropoff     geo.Point `json:"dropoff"`
	VehicleType string    `json:"vehicle_type"`
}

// Service implements the customer API independent of HTTP.
type Service struct {
	Store    Store
	Quotes   QuoteStore
	Surge    SurgeSource
	Router   osrm.Router
	Indexer  geo.Indexer
	Clock    clock.Clock
	IDs      ids.Generator
	QuoteTTL time.Duration // 2 min
	OrderTTL time.Duration // 120 s without a match -> EXPIRED
}

func (s *Service) Quote(ctx context.Context, req QuoteRequest) (StoredQuote, error) {
	if !pricing.ValidVehicle(req.VehicleType) {
		return StoredQuote{}, fmt.Errorf("%w: unknown vehicle_type %q", ErrInvalid, req.VehicleType)
	}
	if !validPoint(req.Pickup) || !validPoint(req.Dropoff) {
		return StoredQuote{}, fmt.Errorf("%w: pickup/dropoff out of range", ErrInvalid)
	}
	route, err := s.Router.Route(ctx, req.Pickup, req.Dropoff)
	if err != nil {
		return StoredQuote{}, fmt.Errorf("routing: %w", err)
	}
	cell8 := s.Indexer.Cell(req.Pickup, geo.ResDriver)
	cell7 := s.Indexer.Parent(cell8, geo.ResSurge)
	mult, err := s.Surge.Multiplier(ctx, cell7)
	if err != nil {
		mult = 1.0 // pricing must never block ordering
	}
	fare, err := pricing.Fare(req.VehicleType, int(route.DistanceMeters+0.5), int(route.DurationSeconds+0.5), pricing.MultiplierBasis(mult))
	if err != nil {
		return StoredQuote{}, err
	}
	now := s.Clock.Now()
	q := StoredQuote{
		ID: s.IDs.New(), Pickup: req.Pickup, Dropoff: req.Dropoff, PickupCell: cell8, SurgeCell: cell7,
		SurgeMultiplier: mult, Fare: fare, CreatedAt: now, ExpiresAt: now.Add(s.QuoteTTL),
	}
	if err := s.Quotes.PutQuote(ctx, q, s.QuoteTTL); err != nil {
		return StoredQuote{}, err
	}
	return q, nil
}

func validPoint(p geo.Point) bool {
	return p.Lat >= -90 && p.Lat <= 90 && p.Lng >= -180 && p.Lng <= 180 && !(p.Lat == 0 && p.Lng == 0)
}

func (s *Service) PlaceOrder(ctx context.Context, quoteID string, customerID int64) (Order, error) {
	q, err := s.Quotes.TakeQuote(ctx, quoteID)
	if err != nil {
		return Order{}, err
	}
	now := s.Clock.Now()
	if !now.Before(q.ExpiresAt) {
		return Order{}, ErrQuoteExpired
	}
	o := Order{
		ID: s.IDs.New(), CustomerID: customerID, VehicleType: q.Fare.VehicleType,
		Pickup: q.Pickup, Dropoff: q.Dropoff, PickupCell: q.PickupCell, Status: OrderSearching,
		QuotedFarePaise: q.Fare.FarePaise, SurgeMultiplier: q.SurgeMultiplier,
		DistanceMeters: q.Fare.DistanceMeters, DurationSeconds: q.Fare.DurationSeconds,
		CreatedAt: now, ExpiresAt: now.Add(s.OrderTTL),
	}
	if err := s.Store.CreateOrder(ctx, o); err != nil {
		return Order{}, err
	}
	return o, nil
}

// MemQuotes is an in-memory QuoteStore.
type MemQuotes struct {
	mu sync.Mutex
	m  map[string]StoredQuote
}

func NewMemQuotes() *MemQuotes { return &MemQuotes{m: map[string]StoredQuote{}} }

func (q *MemQuotes) PutQuote(_ context.Context, sq StoredQuote, _ time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.m[sq.ID] = sq
	return nil
}

func (q *MemQuotes) TakeQuote(_ context.Context, id string) (StoredQuote, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	sq, ok := q.m[id]
	if !ok {
		return StoredQuote{}, ErrQuoteExpired
	}
	delete(q.m, id)
	return sq, nil
}
