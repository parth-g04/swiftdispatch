package orders_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/ids"
	"swiftdispatch/internal/orders"
	"swiftdispatch/internal/orders/orderstest"
	"swiftdispatch/internal/osrm"
)

func TestMemStoreConformance(t *testing.T) {
	orderstest.Run(t, orderstest.Harness{
		New: func(t *testing.T) orders.Store { return orders.NewMemStore() },
		InsertRawOffer: func(t *testing.T, s orders.Store, o orders.Offer) {
			s.(*orders.MemStore).InsertOfferUnsafe(o)
		},
	})
}

// Exhaustive check of every (from, to) pair against the documented tables.
func TestStateMachinesExhaustive(t *testing.T) {
	legalOrder := map[[2]orders.OrderStatus]bool{
		{"SEARCHING", "OFFERED"}: true, {"SEARCHING", "EXPIRED"}: true, {"SEARCHING", "CANCELLED"}: true,
		{"OFFERED", "SEARCHING"}: true, {"OFFERED", "ASSIGNED"}: true, {"OFFERED", "CANCELLED"}: true,
		{"ASSIGNED", "CANCELLED"}: true,
	}
	for _, a := range orders.AllOrderStatuses {
		for _, b := range orders.AllOrderStatuses {
			if got := orders.CanTransitionOrder(a, b); got != legalOrder[[2]orders.OrderStatus{a, b}] {
				t.Errorf("order %s->%s: %v", a, b, got)
			}
		}
	}
	legalTrip := map[[2]orders.TripStatus]bool{
		{"ACCEPTED", "ARRIVING"}: true, {"ACCEPTED", "CANCELLED"}: true,
		{"ARRIVING", "ARRIVED"}: true, {"ARRIVING", "CANCELLED"}: true,
		{"ARRIVED", "PICKED_UP"}: true, {"ARRIVED", "CANCELLED"}: true,
		{"PICKED_UP", "DELIVERED"}: true,
	}
	for _, a := range orders.AllTripStatuses {
		for _, b := range orders.AllTripStatuses {
			if got := orders.CanTransitionTrip(a, b); got != legalTrip[[2]orders.TripStatus{a, b}] {
				t.Errorf("trip %s->%s: %v", a, b, got)
			}
		}
	}
	for _, a := range orders.AllOfferStatuses {
		for _, b := range orders.AllOfferStatuses {
			want := a == orders.OfferPending && b != orders.OfferPending
			if got := orders.CanTransitionOffer(a, b); got != want {
				t.Errorf("offer %s->%s: %v", a, b, got)
			}
		}
	}
}

func TestServiceQuoteAndOrder(t *testing.T) {
	clk := clock.NewManual(time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC))
	svc := &orders.Service{
		Store: orders.NewMemStore(), Quotes: orders.NewMemQuotes(), Surge: orders.FixedSurge(1.5),
		Router: osrm.NewSynthetic(geo.NagpurBBox), Indexer: geo.NewHexGrid(21.15), Clock: clk,
		IDs: ids.NewSeeded(1), QuoteTTL: 2 * time.Minute, OrderTTL: 120 * time.Second,
	}
	ctx := context.Background()
	q, err := svc.Quote(ctx, orders.QuoteRequest{Pickup: geo.Point{Lat: 21.14, Lng: 79.08}, Dropoff: geo.Point{Lat: 21.17, Lng: 79.05}, VehicleType: "3W"})
	if err != nil {
		t.Fatal(err)
	}
	if q.Fare.SurgeBasis != 150 || q.Fare.FarePaise != (q.Fare.BaseFarePaise*150+50)/100 || q.Fare.DistanceMeters <= 0 {
		t.Fatalf("quote %+v", q.Fare)
	}
	if _, err := svc.Quote(ctx, orders.QuoteRequest{Pickup: geo.Point{Lat: 21.14, Lng: 79.08}, Dropoff: geo.Point{Lat: 21.17, Lng: 79.05}, VehicleType: "BUS"}); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("bad vehicle: %v", err)
	}
	o, err := svc.PlaceOrder(ctx, q.ID, 99)
	if err != nil || o.Status != orders.OrderSearching || o.QuotedFarePaise != q.Fare.FarePaise || o.ExpiresAt.Sub(o.CreatedAt) != 120*time.Second {
		t.Fatalf("order %+v %v", o, err)
	}
	if _, err := svc.PlaceOrder(ctx, q.ID, 99); !errors.Is(err, orders.ErrQuoteExpired) {
		t.Fatalf("quote reuse: %v", err)
	}
	q2, _ := svc.Quote(ctx, orders.QuoteRequest{Pickup: geo.Point{Lat: 21.14, Lng: 79.08}, Dropoff: geo.Point{Lat: 21.17, Lng: 79.05}, VehicleType: "2W"})
	clk.Advance(3 * time.Minute)
	if _, err := svc.PlaceOrder(ctx, q2.ID, 99); !errors.Is(err, orders.ErrQuoteExpired) {
		t.Fatalf("stale quote: %v", err)
	}
}
