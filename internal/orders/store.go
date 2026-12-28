package orders

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Store is the persistence boundary. Every method that changes more than
// one row is atomic (a transaction in Postgres, a mutex here) and uses
// optimistic locking on orders.version / trips.version.
type Store interface {
	CreateOrder(ctx context.Context, o Order) error
	GetOrder(ctx context.Context, id string) (Order, error)
	// ListSearching returns SEARCHING orders, oldest first (FIFO).
	ListSearching(ctx context.Context, limit int) ([]Order, error)

	// OfferOrder moves the order SEARCHING -> OFFERED (only if its version
	// still equals expectedVersion) and inserts the PENDING offer.
	OfferOrder(ctx context.Context, orderID string, expectedVersion int, offer Offer) (Order, error)
	// AcceptOffer: offer PENDING -> ACCEPTED, order OFFERED -> ASSIGNED,
	// trip inserted. Exactly one concurrent accept per order can succeed.
	AcceptOffer(ctx context.Context, p AcceptParams) (Trip, Order, error)
	// RejectOffer: offer PENDING -> DECLINED|TIMEOUT, order OFFERED ->
	// SEARCHING with the driver added to excluded_drivers.
	RejectOffer(ctx context.Context, offerID string, status OfferStatus, now time.Time) (Offer, Order, error)
	GetOffer(ctx context.Context, id string) (Offer, error)
	PendingOffersBefore(ctx context.Context, cutoff time.Time) ([]Offer, error)

	// ExpireOrders moves SEARCHING orders whose expires_at <= now to EXPIRED.
	ExpireOrders(ctx context.Context, now time.Time) ([]Order, error)
	// CancelOrder cancels a SEARCHING/OFFERED/ASSIGNED order; a pending
	// offer is closed as DECLINED and a non-final trip is cancelled.
	CancelOrder(ctx context.Context, id string, now time.Time) (Order, *Trip, *Offer, error)

	GetTrip(ctx context.Context, id string) (Trip, error)
	TripByOrder(ctx context.Context, orderID string) (Trip, error)
	// AdvanceTrip applies a driver trip event, enforcing the state machine.
	AdvanceTrip(ctx context.Context, tripID string, to TripStatus, now time.Time) (Trip, error)
}

// MemStore is a complete in-memory Store used by unit tests and the offline
// simulator. All operations are serialised by one mutex, which gives the
// same atomicity guarantees as the Postgres transactions.
type MemStore struct {
	mu        sync.Mutex
	orders    map[string]*Order
	offers    map[string]*Offer
	trips     map[string]*Trip
	tripOf    map[string]string // order id -> trip id
	searching map[string]bool
	pending   map[string]bool
}

func NewMemStore() *MemStore {
	return &MemStore{
		orders: map[string]*Order{}, offers: map[string]*Offer{}, trips: map[string]*Trip{},
		tripOf: map[string]string{}, searching: map[string]bool{}, pending: map[string]bool{},
	}
}

func cloneOrder(o *Order) Order {
	c := *o
	c.ExcludedDrivers = append([]int64(nil), o.ExcludedDrivers...)
	return c
}

func (m *MemStore) CreateOrder(_ context.Context, o Order) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.orders[o.ID]; ok {
		return ErrConflict
	}
	if o.Status == "" {
		o.Status = OrderSearching
	}
	c := o
	m.orders[o.ID] = &c
	if o.Status == OrderSearching {
		m.searching[o.ID] = true
	}
	return nil
}

func (m *MemStore) GetOrder(_ context.Context, id string) (Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.orders[id]
	if !ok {
		return Order{}, ErrNotFound
	}
	return cloneOrder(o), nil
}

func (m *MemStore) ListSearching(_ context.Context, limit int) ([]Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Order, 0, len(m.searching))
	for id := range m.searching {
		out = append(out, cloneOrder(m.orders[id]))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// setOrderStatus must be called with the lock held.
func (m *MemStore) setOrderStatus(o *Order, to OrderStatus) error {
	if !CanTransitionOrder(o.Status, to) {
		return illegal("order", o.Status, to)
	}
	o.Status = to
	o.Version++
	if to == OrderSearching {
		m.searching[o.ID] = true
	} else {
		delete(m.searching, o.ID)
	}
	return nil
}

func (m *MemStore) OfferOrder(_ context.Context, orderID string, expectedVersion int, offer Offer) (Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.orders[orderID]
	if !ok {
		return Order{}, ErrNotFound
	}
	if o.Version != expectedVersion || o.Status != OrderSearching {
		return Order{}, ErrConflict
	}
	if err := m.setOrderStatus(o, OrderOffered); err != nil {
		return Order{}, err
	}
	offer.OrderID = orderID
	offer.Status = OfferPending
	c := offer
	m.offers[offer.ID] = &c
	m.pending[offer.ID] = true
	return cloneOrder(o), nil
}

// InsertOfferUnsafe adds an offer without touching the order. Tests use it
// to construct the "two drivers accept the same order" race.
func (m *MemStore) InsertOfferUnsafe(offer Offer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	offer.Status = OfferPending
	c := offer
	m.offers[offer.ID] = &c
	m.pending[offer.ID] = true
}

func (m *MemStore) AcceptOffer(_ context.Context, p AcceptParams) (Trip, Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	of, ok := m.offers[p.OfferID]
	if !ok {
		return Trip{}, Order{}, ErrNotFound
	}
	if of.Status != OfferPending {
		return Trip{}, Order{}, ErrConflict
	}
	o := m.orders[of.OrderID]
	if o == nil || o.Status != OrderOffered {
		return Trip{}, Order{}, ErrConflict
	}
	if _, exists := m.tripOf[o.ID]; exists {
		return Trip{}, Order{}, ErrConflict
	}
	of.Status = OfferAccepted
	of.RespondedAt = p.Now
	delete(m.pending, of.ID)
	if err := m.setOrderStatus(o, OrderAssigned); err != nil {
		return Trip{}, Order{}, err
	}
	t := &Trip{
		ID: p.TripID, OrderID: o.ID, DriverID: of.DriverID, Status: TripAccepted,
		PickupETASeconds: of.ETASeconds, AssignedAt: p.Now, Strategy: p.Strategy,
	}
	m.trips[t.ID] = t
	m.tripOf[o.ID] = t.ID
	return *t, cloneOrder(o), nil
}

func (m *MemStore) RejectOffer(_ context.Context, offerID string, status OfferStatus, now time.Time) (Offer, Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	of, ok := m.offers[offerID]
	if !ok {
		return Offer{}, Order{}, ErrNotFound
	}
	if status != OfferDeclined && status != OfferTimeout {
		return Offer{}, Order{}, illegal("offer", of.Status, status)
	}
	if of.Status != OfferPending {
		return Offer{}, Order{}, ErrConflict
	}
	of.Status = status
	of.RespondedAt = now
	delete(m.pending, of.ID)
	o := m.orders[of.OrderID]
	if o != nil && o.Status == OrderOffered {
		if !o.Excludes(of.DriverID) {
			o.ExcludedDrivers = append(o.ExcludedDrivers, of.DriverID)
		}
		if err := m.setOrderStatus(o, OrderSearching); err != nil {
			return Offer{}, Order{}, err
		}
	}
	var oc Order
	if o != nil {
		oc = cloneOrder(o)
	}
	return *of, oc, nil
}

func (m *MemStore) GetOffer(_ context.Context, id string) (Offer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	of, ok := m.offers[id]
	if !ok {
		return Offer{}, ErrNotFound
	}
	return *of, nil
}

func (m *MemStore) PendingOffersBefore(_ context.Context, cutoff time.Time) ([]Offer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Offer
	for id := range m.pending {
		if of := m.offers[id]; !of.CreatedAt.After(cutoff) {
			out = append(out, *of)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MemStore) ExpireOrders(_ context.Context, now time.Time) ([]Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Order
	for id := range m.searching {
		o := m.orders[id]
		if !o.ExpiresAt.After(now) {
			if err := m.setOrderStatus(o, OrderExpired); err == nil {
				out = append(out, cloneOrder(o))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MemStore) CancelOrder(_ context.Context, id string, now time.Time) (Order, *Trip, *Offer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.orders[id]
	if !ok {
		return Order{}, nil, nil, ErrNotFound
	}
	var trip *Trip
	if tid, ok := m.tripOf[id]; ok {
		t := m.trips[tid]
		if !CanTransitionTrip(t.Status, TripCancelled) {
			return Order{}, nil, nil, illegal("trip", t.Status, TripCancelled)
		}
	}
	if err := m.setOrderStatus(o, OrderCancelled); err != nil {
		return Order{}, nil, nil, err
	}
	var closed *Offer
	for oid := range m.pending {
		if of := m.offers[oid]; of.OrderID == id {
			of.Status = OfferDeclined
			of.RespondedAt = now
			delete(m.pending, oid)
			c := *of
			closed = &c
		}
	}
	if tid, ok := m.tripOf[id]; ok {
		t := m.trips[tid]
		t.Status = TripCancelled
		t.Version++
		c := *t
		trip = &c
	}
	return cloneOrder(o), trip, closed, nil
}

func (m *MemStore) GetTrip(_ context.Context, id string) (Trip, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.trips[id]
	if !ok {
		return Trip{}, ErrNotFound
	}
	return *t, nil
}

func (m *MemStore) TripByOrder(_ context.Context, orderID string) (Trip, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tid, ok := m.tripOf[orderID]
	if !ok {
		return Trip{}, ErrNotFound
	}
	return *m.trips[tid], nil
}

func (m *MemStore) AdvanceTrip(_ context.Context, tripID string, to TripStatus, now time.Time) (Trip, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.trips[tripID]
	if !ok {
		return Trip{}, ErrNotFound
	}
	if !CanTransitionTrip(t.Status, to) {
		return Trip{}, illegal("trip", t.Status, to)
	}
	if to == TripCancelled {
		// cancelling a trip also cancels its order
		if o := m.orders[t.OrderID]; o != nil && o.Status == OrderAssigned {
			_ = m.setOrderStatus(o, OrderCancelled)
		}
	}
	t.Status = to
	t.Version++
	switch to {
	case TripPickedUp:
		t.PickedUpAt = now
	case TripDelivered:
		t.DeliveredAt = now
	}
	return *t, nil
}
