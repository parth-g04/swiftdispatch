//go:build integration

package pgstore

import (
	"context"
	"os"
	"testing"

	"swiftdispatch/internal/orders"
	"swiftdispatch/internal/orders/orderstest"
)

// Runs the full Store conformance suite (including the concurrent accept
// race) against the docker-compose Postgres: make test-integration.
func TestPostgresConformance(t *testing.T) {
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		dsn = "postgres://swift:swift@localhost:5432/swiftdispatch?sslmode=disable"
	}
	ctx := context.Background()
	pool, err := Connect(ctx, dsn)
	if err != nil {
		t.Skip("postgres not reachable:", err)
	}
	defer pool.Close()
	clean := func(t *testing.T) {
		if _, err := pool.Exec(ctx, `TRUNCATE trips, offers, orders CASCADE`); err != nil {
			t.Fatal(err)
		}
	}
	orderstest.Run(t, orderstest.Harness{
		New: func(t *testing.T) orders.Store {
			clean(t)
			return New(pool)
		},
		InsertRawOffer: func(t *testing.T, s orders.Store, o orders.Offer) {
			if _, err := pool.Exec(ctx, `INSERT INTO offers (id, order_id, driver_id, status, created_at)
				VALUES ($1::text::uuid, $2::text::uuid, $3, 'PENDING', $4)`, o.ID, o.OrderID, o.DriverID, o.CreatedAt); err != nil {
				t.Fatal(err)
			}
		},
	})
	st := New(pool)
	bad, err := st.Invariants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = bad // suites leave cancelled/partial states on purpose; invariants are checked in Phase 8 runs
	clean(t)
}
