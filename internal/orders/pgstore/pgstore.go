// Package pgstore is the PostgreSQL + PostGIS implementation of
// orders.Store (pgx v5). Multi-row changes run in transactions and use
// optimistic locking on orders.version / trips.version; the UNIQUE
// constraint on trips.order_id is the last line of defence against double
// assignment.
package pgstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/orders"
)

type Store struct {
	Pool *pgxpool.Pool
}

// Connect retries until Postgres answers (containers start in any order).
func Connect(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	for {
		pool, err := pgxpool.New(ctx, dsn)
		if err == nil {
			if err = pool.Ping(ctx); err == nil {
				return pool, nil
			}
			pool.Close()
		}
		slog.Warn("waiting for postgres", "err", err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("postgres: %w", err)
		case <-time.After(time.Second):
		}
	}
}

func New(pool *pgxpool.Pool) *Store { return &Store{Pool: pool} }

// querier is satisfied by both *pgxpool.Pool and pgx.Tx.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// UUID parameters are passed as text and cast ($1::text::uuid) so pgx never
// has to guess how to encode a Go string as uuid.
const orderCols = `id::text, customer_id, vehicle_type,
	ST_Y(pickup::geometry), ST_X(pickup::geometry), ST_Y(dropoff::geometry), ST_X(dropoff::geometry),
	pickup_cell, status, quoted_fare_paise, surge_multiplier::float8, created_at, expires_at, version,
	excluded_drivers, COALESCE(distance_m, 0), COALESCE(duration_s, 0)`

const offerCols = `id::text, order_id::text, driver_id, status, COALESCE(eta_s, 0), created_at, responded_at`

const tripCols = `id::text, order_id::text, driver_id, status, COALESCE(pickup_eta_s, 0), assigned_at,
	picked_up_at, delivered_at, COALESCE(strategy, ''), version`

func scanOrder(row pgx.Row) (orders.Order, error) {
	var o orders.Order
	var status string
	err := row.Scan(&o.ID, &o.CustomerID, &o.VehicleType, &o.Pickup.Lat, &o.Pickup.Lng, &o.Dropoff.Lat, &o.Dropoff.Lng,
		&o.PickupCell, &status, &o.QuotedFarePaise, &o.SurgeMultiplier, &o.CreatedAt, &o.ExpiresAt, &o.Version,
		&o.ExcludedDrivers, &o.DistanceMeters, &o.DurationSeconds)
	o.Status = orders.OrderStatus(status)
	return o, err
}

func scanOffer(row pgx.Row) (orders.Offer, error) {
	var of orders.Offer
	var status string
	var responded *time.Time
	err := row.Scan(&of.ID, &of.OrderID, &of.DriverID, &status, &of.ETASeconds, &of.CreatedAt, &responded)
	of.Status = orders.OfferStatus(status)
	if responded != nil {
		of.RespondedAt = *responded
	}
	return of, err
}

func scanTrip(row pgx.Row) (orders.Trip, error) {
	var t orders.Trip
	var status string
	var picked, delivered *time.Time
	err := row.Scan(&t.ID, &t.OrderID, &t.DriverID, &status, &t.PickupETASeconds, &t.AssignedAt, &picked, &delivered, &t.Strategy, &t.Version)
	t.Status = orders.TripStatus(status)
	if picked != nil {
		t.PickedUpAt = *picked
	}
	if delivered != nil {
		t.DeliveredAt = *delivered
	}
	return t, err
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return orders.ErrNotFound
	}
	return err
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// inTx runs fn in a transaction (READ COMMITTED; correctness comes from
// conditional UPDATEs + version checks, which re-check after row locks).
func (s *Store) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CreateOrder(ctx context.Context, o orders.Order) error {
	if o.Status == "" {
		o.Status = orders.OrderSearching
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO orders (id, customer_id, vehicle_type, pickup, dropoff, pickup_cell, status,
		quoted_fare_paise, surge_multiplier, created_at, expires_at, version, excluded_drivers, distance_m, duration_s)
		VALUES ($1::text::uuid, $2, $3,
		  ST_SetSRID(ST_MakePoint($4, $5), 4326)::geography, ST_SetSRID(ST_MakePoint($6, $7), 4326)::geography,
		  $8, $9, $10, $11, $12, $13, 0, '{}', $14, $15)`,
		o.ID, o.CustomerID, o.VehicleType, o.Pickup.Lng, o.Pickup.Lat, o.Dropoff.Lng, o.Dropoff.Lat,
		o.PickupCell, string(o.Status), o.QuotedFarePaise, o.SurgeMultiplier, o.CreatedAt, o.ExpiresAt,
		o.DistanceMeters, o.DurationSeconds)
	if isUniqueViolation(err) {
		return orders.ErrConflict
	}
	return err
}

func (s *Store) GetOrder(ctx context.Context, id string) (orders.Order, error) {
	o, err := scanOrder(s.Pool.QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE id = $1::text::uuid`, id))
	return o, notFound(err)
}

func (s *Store) ListSearching(ctx context.Context, limit int) ([]orders.Order, error) {
	if limit <= 0 {
		limit = 100000
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+orderCols+` FROM orders WHERE status = 'SEARCHING' ORDER BY created_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []orders.Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// conflictOrNotFound distinguishes "row exists but condition failed" from "no row".
func conflictOrNotFound(ctx context.Context, q querier, table, id string) error {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1::text::uuid)`, id).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return orders.ErrConflict
	}
	return orders.ErrNotFound
}

func (s *Store) OfferOrder(ctx context.Context, orderID string, expectedVersion int, of orders.Offer) (orders.Order, error) {
	var out orders.Order
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		o, err := scanOrder(tx.QueryRow(ctx, `UPDATE orders SET status = 'OFFERED', version = version + 1
			WHERE id = $1::text::uuid AND version = $2 AND status = 'SEARCHING' RETURNING `+orderCols, orderID, expectedVersion))
		if errors.Is(err, pgx.ErrNoRows) {
			return conflictOrNotFound(ctx, tx, "orders", orderID)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO offers (id, order_id, driver_id, status, created_at, eta_s)
			VALUES ($1::text::uuid, $2::text::uuid, $3, 'PENDING', $4, $5)`, of.ID, orderID, of.DriverID, of.CreatedAt, of.ETASeconds); err != nil {
			return err
		}
		out = o
		return nil
	})
	return out, err
}

func (s *Store) AcceptOffer(ctx context.Context, p orders.AcceptParams) (orders.Trip, orders.Order, error) {
	var trip orders.Trip
	var ord orders.Order
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var orderID string
		var driverID int64
		var eta int
		err := tx.QueryRow(ctx, `UPDATE offers SET status = 'ACCEPTED', responded_at = $2
			WHERE id = $1::text::uuid AND status = 'PENDING' RETURNING order_id::text, driver_id, COALESCE(eta_s, 0)`,
			p.OfferID, p.Now).Scan(&orderID, &driverID, &eta)
		if errors.Is(err, pgx.ErrNoRows) {
			return conflictOrNotFound(ctx, tx, "offers", p.OfferID)
		}
		if err != nil {
			return err
		}
		// optimistic lock on the order version
		var version int
		if err := tx.QueryRow(ctx, `SELECT version FROM orders WHERE id = $1::text::uuid`, orderID).Scan(&version); err != nil {
			return notFound(err)
		}
		ord, err = scanOrder(tx.QueryRow(ctx, `UPDATE orders SET status = 'ASSIGNED', version = version + 1
			WHERE id = $1::text::uuid AND version = $2 AND status = 'OFFERED' RETURNING `+orderCols, orderID, version))
		if errors.Is(err, pgx.ErrNoRows) {
			return orders.ErrConflict
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO drivers (id) VALUES ($1) ON CONFLICT (id) DO NOTHING`, driverID); err != nil {
			return err
		}
		trip, err = scanTrip(tx.QueryRow(ctx, `INSERT INTO trips (id, order_id, driver_id, status, pickup_eta_s, assigned_at, strategy, version)
			VALUES ($1::text::uuid, $2::text::uuid, $3, 'ACCEPTED', $4, $5, $6, 0) RETURNING `+tripCols,
			p.TripID, orderID, driverID, eta, p.Now, p.Strategy))
		if isUniqueViolation(err) {
			return orders.ErrConflict
		}
		return err
	})
	return trip, ord, err
}

func (s *Store) RejectOffer(ctx context.Context, offerID string, status orders.OfferStatus, now time.Time) (orders.Offer, orders.Order, error) {
	if status != orders.OfferDeclined && status != orders.OfferTimeout {
		return orders.Offer{}, orders.Order{}, fmt.Errorf("%w: offer PENDING -> %s via reject", orders.ErrIllegalTransition, status)
	}
	var of orders.Offer
	var ord orders.Order
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		of, err = scanOffer(tx.QueryRow(ctx, `UPDATE offers SET status = $2::text, responded_at = $3
			WHERE id = $1::text::uuid AND status = 'PENDING' RETURNING `+offerCols, offerID, string(status), now))
		if errors.Is(err, pgx.ErrNoRows) {
			return conflictOrNotFound(ctx, tx, "offers", offerID)
		}
		if err != nil {
			return err
		}
		ord, err = scanOrder(tx.QueryRow(ctx, `UPDATE orders SET status = 'SEARCHING', version = version + 1,
			excluded_drivers = CASE WHEN $2::bigint = ANY(excluded_drivers) THEN excluded_drivers
			                        ELSE array_append(excluded_drivers, $2::bigint) END
			WHERE id = $1::text::uuid AND status = 'OFFERED' RETURNING `+orderCols, of.OrderID, of.DriverID))
		if errors.Is(err, pgx.ErrNoRows) { // order was cancelled meanwhile
			ord, err = scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE id = $1::text::uuid`, of.OrderID))
		}
		return err
	})
	return of, ord, err
}

func (s *Store) GetOffer(ctx context.Context, id string) (orders.Offer, error) {
	of, err := scanOffer(s.Pool.QueryRow(ctx, `SELECT `+offerCols+` FROM offers WHERE id = $1::text::uuid`, id))
	return of, notFound(err)
}

func (s *Store) PendingOffersBefore(ctx context.Context, cutoff time.Time) ([]orders.Offer, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+offerCols+` FROM offers WHERE status = 'PENDING' AND created_at <= $1 ORDER BY id`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []orders.Offer
	for rows.Next() {
		of, err := scanOffer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, of)
	}
	return out, rows.Err()
}

func (s *Store) ExpireOrders(ctx context.Context, now time.Time) ([]orders.Order, error) {
	rows, err := s.Pool.Query(ctx, `UPDATE orders SET status = 'EXPIRED', version = version + 1
		WHERE status = 'SEARCHING' AND expires_at <= $1 RETURNING `+orderCols, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []orders.Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Store) CancelOrder(ctx context.Context, id string, now time.Time) (orders.Order, *orders.Trip, *orders.Offer, error) {
	var ord orders.Order
	var trip *orders.Trip
	var closed *orders.Offer
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM orders WHERE id = $1::text::uuid FOR UPDATE`, id).Scan(&status); err != nil {
			return notFound(err)
		}
		from := orders.OrderStatus(status)
		if !orders.CanTransitionOrder(from, orders.OrderCancelled) {
			return fmt.Errorf("%w: order %s -> CANCELLED", orders.ErrIllegalTransition, from)
		}
		if from == orders.OrderAssigned {
			var ts string
			if err := tx.QueryRow(ctx, `SELECT status FROM trips WHERE order_id = $1::text::uuid FOR UPDATE`, id).Scan(&ts); err == nil &&
				!orders.CanTransitionTrip(orders.TripStatus(ts), orders.TripCancelled) {
				return fmt.Errorf("%w: trip %s -> CANCELLED", orders.ErrIllegalTransition, ts)
			}
		}
		var err error
		ord, err = scanOrder(tx.QueryRow(ctx, `UPDATE orders SET status = 'CANCELLED', version = version + 1
			WHERE id = $1::text::uuid RETURNING `+orderCols, id))
		if err != nil {
			return err
		}
		of, err := scanOffer(tx.QueryRow(ctx, `UPDATE offers SET status = 'DECLINED', responded_at = $2
			WHERE order_id = $1::text::uuid AND status = 'PENDING' RETURNING `+offerCols, id, now))
		if err == nil {
			closed = &of
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		t, err := scanTrip(tx.QueryRow(ctx, `UPDATE trips SET status = 'CANCELLED', version = version + 1
			WHERE order_id = $1::text::uuid AND status IN ('ACCEPTED','ARRIVING','ARRIVED') RETURNING `+tripCols, id))
		if err == nil {
			trip = &t
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	})
	return ord, trip, closed, err
}

func (s *Store) GetTrip(ctx context.Context, id string) (orders.Trip, error) {
	t, err := scanTrip(s.Pool.QueryRow(ctx, `SELECT `+tripCols+` FROM trips WHERE id = $1::text::uuid`, id))
	return t, notFound(err)
}

func (s *Store) TripByOrder(ctx context.Context, orderID string) (orders.Trip, error) {
	t, err := scanTrip(s.Pool.QueryRow(ctx, `SELECT `+tripCols+` FROM trips WHERE order_id = $1::text::uuid`, orderID))
	return t, notFound(err)
}

func (s *Store) AdvanceTrip(ctx context.Context, tripID string, to orders.TripStatus, now time.Time) (orders.Trip, error) {
	var out orders.Trip
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var status, orderID string
		var version int
		if err := tx.QueryRow(ctx, `SELECT status, version, order_id::text FROM trips WHERE id = $1::text::uuid FOR UPDATE`, tripID).
			Scan(&status, &version, &orderID); err != nil {
			return notFound(err)
		}
		if !orders.CanTransitionTrip(orders.TripStatus(status), to) {
			return fmt.Errorf("%w: trip %s -> %s", orders.ErrIllegalTransition, status, to)
		}
		var err error
		out, err = scanTrip(tx.QueryRow(ctx, `UPDATE trips SET status = $3::text, version = version + 1,
			picked_up_at = CASE WHEN $3::text = 'PICKED_UP' THEN $4::timestamptz ELSE picked_up_at END,
			delivered_at = CASE WHEN $3::text = 'DELIVERED' THEN $4::timestamptz ELSE delivered_at END
			WHERE id = $1::text::uuid AND version = $2 RETURNING `+tripCols, tripID, version, string(to), now))
		if errors.Is(err, pgx.ErrNoRows) {
			return orders.ErrConflict
		}
		if err != nil {
			return err
		}
		if to == orders.TripCancelled {
			_, err = tx.Exec(ctx, `UPDATE orders SET status = 'CANCELLED', version = version + 1
				WHERE id = $1::text::uuid AND status = 'ASSIGNED'`, orderID)
		}
		return err
	})
	return out, err
}

var _ orders.Store = (*Store)(nil)

// ---- read models for ops-gateway, pricing-svc and invariant checks --------

type MapOrder struct {
	ID          string  `json:"id"`
	Lat         float64 `json:"lat"`
	Lng         float64 `json:"lng"`
	Status      string  `json:"status"`
	VehicleType string  `json:"vehicle_type"`
}

func (s *Store) OpenOrders(ctx context.Context, limit int) ([]MapOrder, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text, ST_Y(pickup::geometry), ST_X(pickup::geometry), status, vehicle_type
		FROM orders WHERE status IN ('SEARCHING','OFFERED') ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MapOrder
	for rows.Next() {
		var o MapOrder
		if err := rows.Scan(&o.ID, &o.Lat, &o.Lng, &o.Status, &o.VehicleType); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

type Assignment struct {
	TripID     string    `json:"trip_id"`
	OrderID    string    `json:"order_id"`
	DriverID   int64     `json:"driver_id"`
	PickupLat  float64   `json:"pickup_lat"`
	PickupLng  float64   `json:"pickup_lng"`
	ETASeconds int       `json:"eta_s"`
	AssignedAt time.Time `json:"assigned_at"`
}

func (s *Store) AssignmentsSince(ctx context.Context, since time.Time) ([]Assignment, error) {
	rows, err := s.Pool.Query(ctx, `SELECT t.id::text, t.order_id::text, t.driver_id, ST_Y(o.pickup::geometry), ST_X(o.pickup::geometry),
		COALESCE(t.pickup_eta_s, 0), t.assigned_at
		FROM trips t JOIN orders o ON o.id = t.order_id WHERE t.assigned_at > $1 ORDER BY t.assigned_at LIMIT 2000`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Assignment
	for rows.Next() {
		var a Assignment
		if err := rows.Scan(&a.TripID, &a.OrderID, &a.DriverID, &a.PickupLat, &a.PickupLng, &a.ETASeconds, &a.AssignedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Summary is GET /v1/metrics/summary.
type Summary struct {
	WindowMinutes     int     `json:"window_minutes"`
	OrdersCreated     int     `json:"orders_created"`
	AssignedWithin60s int     `json:"assigned_within_60s"`
	MatchRate         float64 `json:"match_rate"`
	AvgPickupETAS     float64 `json:"avg_pickup_eta_s"`
	P90PickupETAS     float64 `json:"p90_pickup_eta_s"`
	OpenOrders        int     `json:"open_orders"`
	Expired           int     `json:"expired"`
	Cancelled         int     `json:"cancelled"`
	ActiveTrips       int     `json:"active_trips"`
	DeliveredTrips    int     `json:"delivered_trips"`
}

func (s *Store) Summary(ctx context.Context, now time.Time, window time.Duration) (Summary, error) {
	since := now.Add(-window)
	sum := Summary{WindowMinutes: int(window.Minutes())}
	// Orders younger than 60 s cannot be judged yet, so the match-rate
	// denominator stops at now-60s.
	err := s.Pool.QueryRow(ctx, `SELECT
		  count(*) FILTER (WHERE o.created_at <= $2),
		  count(*) FILTER (WHERE o.created_at <= $2 AND t.assigned_at IS NOT NULL AND t.assigned_at - o.created_at <= interval '60 seconds'),
		  count(*) FILTER (WHERE o.status = 'EXPIRED'),
		  count(*) FILTER (WHERE o.status = 'CANCELLED')
		FROM orders o LEFT JOIN trips t ON t.order_id = o.id
		WHERE o.created_at > $1`, since, now.Add(-60*time.Second)).
		Scan(&sum.OrdersCreated, &sum.AssignedWithin60s, &sum.Expired, &sum.Cancelled)
	if err != nil {
		return sum, err
	}
	if sum.OrdersCreated > 0 {
		sum.MatchRate = float64(sum.AssignedWithin60s) / float64(sum.OrdersCreated)
	}
	err = s.Pool.QueryRow(ctx, `SELECT COALESCE(avg(pickup_eta_s), 0)::float8,
		  COALESCE(percentile_cont(0.9) WITHIN GROUP (ORDER BY pickup_eta_s), 0)::float8,
		  count(*) FILTER (WHERE status IN ('ACCEPTED','ARRIVING','ARRIVED','PICKED_UP')),
		  count(*) FILTER (WHERE status = 'DELIVERED')
		FROM trips WHERE assigned_at > $1`, since).Scan(&sum.AvgPickupETAS, &sum.P90PickupETAS, &sum.ActiveTrips, &sum.DeliveredTrips)
	if err != nil {
		return sum, err
	}
	err = s.Pool.QueryRow(ctx, `SELECT count(*) FROM orders WHERE status IN ('SEARCHING','OFFERED')`).Scan(&sum.OpenOrders)
	return sum, err
}

// DemandByCell8 counts orders created since `since`, per pickup res-8 cell.
func (s *Store) DemandByCell8(ctx context.Context, since time.Time) (map[string]int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT pickup_cell, count(*) FROM orders WHERE created_at > $1 GROUP BY pickup_cell`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var c string
		var n int
		if err := rows.Scan(&c, &n); err != nil {
			return nil, err
		}
		out[c] = n
	}
	return out, rows.Err()
}

// Invariants returns human-readable violations of the no-double-assignment
// rules (Phase 8). Empty slice = healthy.
func (s *Store) Invariants(ctx context.Context) ([]string, error) {
	checks := []struct{ name, sql string }{
		{"driver with more than one active trip", `SELECT count(*) FROM (SELECT driver_id FROM trips
			WHERE status IN ('ACCEPTED','ARRIVING','ARRIVED','PICKED_UP') GROUP BY driver_id HAVING count(*) > 1) x`},
		{"order with more than one trip", `SELECT count(*) FROM (SELECT order_id FROM trips GROUP BY order_id HAVING count(*) > 1) x`},
		{"order with more than one accepted offer", `SELECT count(*) FROM (SELECT order_id FROM offers WHERE status = 'ACCEPTED'
			GROUP BY order_id HAVING count(*) > 1) x`},
		{"ASSIGNED order without trip", `SELECT count(*) FROM orders o WHERE o.status = 'ASSIGNED'
			AND NOT EXISTS (SELECT 1 FROM trips t WHERE t.order_id = o.id)`},
		{"OFFERED order without exactly one pending offer", `SELECT count(*) FROM orders o WHERE o.status = 'OFFERED'
			AND (SELECT count(*) FROM offers f WHERE f.order_id = o.id AND f.status = 'PENDING') <> 1`},
	}
	var bad []string
	for _, c := range checks {
		var n int
		if err := s.Pool.QueryRow(ctx, c.sql).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			bad = append(bad, fmt.Sprintf("%s: %d", c.name, n))
		}
	}
	return bad, nil
}

// Point helper for callers that only have lat/lng.
func Point(lat, lng float64) geo.Point { return geo.Point{Lat: lat, Lng: lng} }
