// Package orderstest is a conformance suite every orders.Store must pass.
// It runs against MemStore in unit tests and against Postgres in
// integration tests (go test -tags integration ./internal/orders/pgstore).
package orderstest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/ids"
	"swiftdispatch/internal/orders"
)

type Harness struct {
	New func(t *testing.T) orders.Store
	// InsertRawOffer inserts a PENDING offer row without touching the order
	// (used to construct the concurrent-accept race).
	InsertRawOffer func(t *testing.T, s orders.Store, o orders.Offer)
}

var base = time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC)

func newOrder(g ids.Generator, created time.Time) orders.Order {
	return orders.Order{
		ID: g.New(), CustomerID: 7, VehicleType: "3W",
		Pickup: geo.Point{Lat: 21.14, Lng: 79.08}, Dropoff: geo.Point{Lat: 21.17, Lng: 79.05},
		PickupCell: "cell", Status: orders.OrderSearching, QuotedFarePaise: 12345,
		SurgeMultiplier: 1, DistanceMeters: 4000, DurationSeconds: 600,
		CreatedAt: created, ExpiresAt: created.Add(120 * time.Second),
	}
}

func mustCreate(t *testing.T, s orders.Store, o orders.Order) orders.Order {
	t.Helper()
	if err := s.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetOrder(context.Background(), o.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func Run(t *testing.T, h Harness) {
	ctx := context.Background()
	g := ids.Crypto{}

	t.Run("create_get_fifo", func(t *testing.T) {
		s := h.New(t)
		o2 := mustCreate(t, s, newOrder(g, base.Add(2*time.Second)))
		o1 := mustCreate(t, s, newOrder(g, base))
		if o1.Status != orders.OrderSearching || o1.QuotedFarePaise != 12345 || o1.Pickup.Lat != 21.14 {
			t.Fatalf("roundtrip %+v", o1)
		}
		list, err := s.ListSearching(ctx, 10)
		if err != nil || len(list) != 2 || list[0].ID != o1.ID || list[1].ID != o2.ID {
			t.Fatalf("fifo: %v %v", list, err)
		}
		if _, err := s.GetOrder(ctx, g.New()); !errors.Is(err, orders.ErrNotFound) {
			t.Fatalf("want not found, got %v", err)
		}
	})

	t.Run("offer_accept_creates_trip", func(t *testing.T) {
		s := h.New(t)
		o := mustCreate(t, s, newOrder(g, base))
		of := orders.Offer{ID: g.New(), DriverID: 1, ETASeconds: 240, CreatedAt: base}
		got, err := s.OfferOrder(ctx, o.ID, o.Version, of)
		if err != nil || got.Status != orders.OrderOffered || got.Version != o.Version+1 {
			t.Fatalf("offer: %+v %v", got, err)
		}
		// stale version must be rejected (optimistic lock)
		if _, err := s.OfferOrder(ctx, o.ID, o.Version, orders.Offer{ID: g.New(), DriverID: 2, CreatedAt: base}); !errors.Is(err, orders.ErrConflict) {
			t.Fatalf("stale version: %v", err)
		}
		if l, _ := s.ListSearching(ctx, 10); len(l) != 0 {
			t.Fatal("offered order must not be searching")
		}
		trip, ord, err := s.AcceptOffer(ctx, orders.AcceptParams{OfferID: of.ID, TripID: g.New(), Strategy: "hungarian", Now: base.Add(5 * time.Second)})
		if err != nil || trip.Status != orders.TripAccepted || trip.DriverID != 1 || trip.PickupETASeconds != 240 || ord.Status != orders.OrderAssigned {
			t.Fatalf("accept: %+v %+v %v", trip, ord, err)
		}
		if _, _, err := s.AcceptOffer(ctx, orders.AcceptParams{OfferID: of.ID, TripID: g.New(), Now: base}); !errors.Is(err, orders.ErrConflict) {
			t.Fatalf("double accept: %v", err)
		}
		bo, err := s.TripByOrder(ctx, o.ID)
		if err != nil || bo.ID != trip.ID {
			t.Fatalf("trip by order %v", err)
		}
		gotOffer, _ := s.GetOffer(ctx, of.ID)
		if gotOffer.Status != orders.OfferAccepted {
			t.Fatalf("offer status %s", gotOffer.Status)
		}
	})

	t.Run("decline_and_timeout_requeue_with_exclusion", func(t *testing.T) {
		s := h.New(t)
		o := mustCreate(t, s, newOrder(g, base))
		of := orders.Offer{ID: g.New(), DriverID: 11, CreatedAt: base}
		o, _ = s.OfferOrder(ctx, o.ID, o.Version, of)
		_, ord, err := s.RejectOffer(ctx, of.ID, orders.OfferDeclined, base.Add(3*time.Second))
		if err != nil || ord.Status != orders.OrderSearching || !ord.Excludes(11) {
			t.Fatalf("decline: %+v %v", ord, err)
		}
		of2 := orders.Offer{ID: g.New(), DriverID: 12, CreatedAt: base.Add(4 * time.Second)}
		if _, err := s.OfferOrder(ctx, o.ID, ord.Version, of2); err != nil {
			t.Fatal(err)
		}
		pend, _ := s.PendingOffersBefore(ctx, base.Add(20*time.Second))
		if len(pend) != 1 || pend[0].ID != of2.ID {
			t.Fatalf("pending: %+v", pend)
		}
		if p, _ := s.PendingOffersBefore(ctx, base); len(p) != 0 {
			t.Fatal("cutoff should exclude newer offers")
		}
		_, ord, err = s.RejectOffer(ctx, of2.ID, orders.OfferTimeout, base.Add(19*time.Second))
		if err != nil || !ord.Excludes(11) || !ord.Excludes(12) || ord.Status != orders.OrderSearching {
			t.Fatalf("timeout: %+v %v", ord, err)
		}
		if _, _, err := s.RejectOffer(ctx, of2.ID, orders.OfferTimeout, base); !errors.Is(err, orders.ErrConflict) {
			t.Fatalf("second reject: %v", err)
		}
		if _, _, err := s.RejectOffer(ctx, of2.ID, orders.OfferAccepted, base); !errors.Is(err, orders.ErrIllegalTransition) {
			t.Fatalf("reject with ACCEPTED must be illegal: %v", err)
		}
	})

	t.Run("concurrent_accept_race_exactly_one_trip", func(t *testing.T) {
		for round := 0; round < 10; round++ {
			s := h.New(t)
			o := mustCreate(t, s, newOrder(g, base))
			a := orders.Offer{ID: g.New(), DriverID: 21, CreatedAt: base}
			if _, err := s.OfferOrder(ctx, o.ID, o.Version, a); err != nil {
				t.Fatal(err)
			}
			b := orders.Offer{ID: g.New(), OrderID: o.ID, DriverID: 22, CreatedAt: base}
			h.InsertRawOffer(t, s, b)
			var wg sync.WaitGroup
			var mu sync.Mutex
			wins, conflicts := 0, 0
			for _, id := range []string{a.ID, b.ID} {
				wg.Add(1)
				go func(id string) {
					defer wg.Done()
					_, _, err := s.AcceptOffer(ctx, orders.AcceptParams{OfferID: id, TripID: g.New(), Now: base})
					mu.Lock()
					defer mu.Unlock()
					if err == nil {
						wins++
					} else if errors.Is(err, orders.ErrConflict) {
						conflicts++
					} else {
						t.Errorf("unexpected error %v", err)
					}
				}(id)
			}
			wg.Wait()
			if wins != 1 || conflicts != 1 {
				t.Fatalf("round %d: wins=%d conflicts=%d", round, wins, conflicts)
			}
		}
	})

	t.Run("expiry", func(t *testing.T) {
		s := h.New(t)
		old := mustCreate(t, s, newOrder(g, base))
		fresh := mustCreate(t, s, newOrder(g, base.Add(100*time.Second)))
		exp, err := s.ExpireOrders(ctx, base.Add(121*time.Second))
		if err != nil || len(exp) != 1 || exp[0].ID != old.ID {
			t.Fatalf("expire %+v %v", exp, err)
		}
		if o, _ := s.GetOrder(ctx, old.ID); o.Status != orders.OrderExpired {
			t.Fatal("not expired")
		}
		if o, _ := s.GetOrder(ctx, fresh.ID); o.Status != orders.OrderSearching {
			t.Fatal("fresh order must stay searching")
		}
		if _, _, _, err := s.CancelOrder(ctx, old.ID, base); !errors.Is(err, orders.ErrIllegalTransition) {
			t.Fatalf("cancel expired must be illegal: %v", err)
		}
	})

	t.Run("cancel_each_state", func(t *testing.T) {
		s := h.New(t)
		// searching
		o := mustCreate(t, s, newOrder(g, base))
		if c, trip, _, err := s.CancelOrder(ctx, o.ID, base); err != nil || c.Status != orders.OrderCancelled || trip != nil {
			t.Fatalf("cancel searching %v", err)
		}
		// offered -> pending offer closed
		o = mustCreate(t, s, newOrder(g, base))
		of := orders.Offer{ID: g.New(), DriverID: 31, CreatedAt: base}
		s.OfferOrder(ctx, o.ID, o.Version, of)
		_, _, closed, err := s.CancelOrder(ctx, o.ID, base)
		if err != nil || closed == nil || closed.DriverID != 31 {
			t.Fatalf("cancel offered: %v %+v", err, closed)
		}
		if got, _ := s.GetOffer(ctx, of.ID); got.Status != orders.OfferDeclined {
			t.Fatalf("offer should be closed, is %s", got.Status)
		}
		// assigned -> trip cancelled
		o = mustCreate(t, s, newOrder(g, base))
		of = orders.Offer{ID: g.New(), DriverID: 32, CreatedAt: base}
		s.OfferOrder(ctx, o.ID, o.Version, of)
		tr, _, _ := s.AcceptOffer(ctx, orders.AcceptParams{OfferID: of.ID, TripID: g.New(), Now: base})
		_, trip, _, err := s.CancelOrder(ctx, o.ID, base)
		if err != nil || trip == nil || trip.Status != orders.TripCancelled || trip.ID != tr.ID {
			t.Fatalf("cancel assigned: %v %+v", err, trip)
		}
		if _, _, _, err := s.CancelOrder(ctx, o.ID, base); !errors.Is(err, orders.ErrIllegalTransition) {
			t.Fatalf("double cancel: %v", err)
		}
		// picked up -> cannot cancel
		o = mustCreate(t, s, newOrder(g, base))
		of = orders.Offer{ID: g.New(), DriverID: 33, CreatedAt: base}
		s.OfferOrder(ctx, o.ID, o.Version, of)
		tr, _, _ = s.AcceptOffer(ctx, orders.AcceptParams{OfferID: of.ID, TripID: g.New(), Now: base})
		for _, st := range []orders.TripStatus{orders.TripArriving, orders.TripArrived, orders.TripPickedUp} {
			if _, err := s.AdvanceTrip(ctx, tr.ID, st, base); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, _, err := s.CancelOrder(ctx, o.ID, base); !errors.Is(err, orders.ErrIllegalTransition) {
			t.Fatalf("cancel after pickup must fail: %v", err)
		}
	})

	t.Run("trip_lifecycle_legal_and_illegal", func(t *testing.T) {
		s := h.New(t)
		o := mustCreate(t, s, newOrder(g, base))
		of := orders.Offer{ID: g.New(), DriverID: 41, CreatedAt: base}
		s.OfferOrder(ctx, o.ID, o.Version, of)
		tr, _, _ := s.AcceptOffer(ctx, orders.AcceptParams{OfferID: of.ID, TripID: g.New(), Now: base})
		if _, err := s.AdvanceTrip(ctx, tr.ID, orders.TripPickedUp, base); !errors.Is(err, orders.ErrIllegalTransition) {
			t.Fatalf("skip ahead must fail: %v", err)
		}
		steps := []orders.TripStatus{orders.TripArriving, orders.TripArrived, orders.TripPickedUp, orders.TripDelivered}
		var last orders.Trip
		for i, st := range steps {
			var err error
			last, err = s.AdvanceTrip(ctx, tr.ID, st, base.Add(time.Duration(i+1)*time.Minute))
			if err != nil {
				t.Fatalf("%s: %v", st, err)
			}
		}
		if last.PickedUpAt.IsZero() || last.DeliveredAt.IsZero() || last.Version != tr.Version+4 {
			t.Fatalf("timestamps/version %+v", last)
		}
		if _, err := s.AdvanceTrip(ctx, tr.ID, orders.TripCancelled, base); !errors.Is(err, orders.ErrIllegalTransition) {
			t.Fatalf("cancel delivered: %v", err)
		}
		if _, err := s.AdvanceTrip(ctx, g.New(), orders.TripArrived, base); !errors.Is(err, orders.ErrNotFound) {
			t.Fatalf("unknown trip: %v", err)
		}
	})

	t.Run("driver_cancel_trip_cancels_order", func(t *testing.T) {
		s := h.New(t)
		o := mustCreate(t, s, newOrder(g, base))
		of := orders.Offer{ID: g.New(), DriverID: 51, CreatedAt: base}
		s.OfferOrder(ctx, o.ID, o.Version, of)
		tr, _, _ := s.AcceptOffer(ctx, orders.AcceptParams{OfferID: of.ID, TripID: g.New(), Now: base})
		if _, err := s.AdvanceTrip(ctx, tr.ID, orders.TripCancelled, base); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.GetOrder(ctx, o.ID); got.Status != orders.OrderCancelled {
			t.Fatalf("order status %s", got.Status)
		}
	})
}
