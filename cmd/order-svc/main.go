// Command order-svc is the customer API (quotes, orders, cancel), runs the
// order expiry job, and applies driver trip events to the trip state
// machine.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/config"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/h3index"
	"swiftdispatch/internal/httpx"
	"swiftdispatch/internal/ids"
	"swiftdispatch/internal/metrics"
	"swiftdispatch/internal/orders"
	"swiftdispatch/internal/orders/pgstore"
	"swiftdispatch/internal/osrm"
	"swiftdispatch/internal/redisx"
)

func main() {
	httpx.SetupLogging("order-svc")
	cfg := config.LoadCommon(":8083")
	ctx, stop := httpx.SignalContext()
	defer stop()

	pool, err := pgstore.Connect(ctx, cfg.PostgresDSN)
	if err != nil {
		fatal(err)
	}
	defer pool.Close()
	rdb, err := redisx.Connect(ctx, cfg.RedisAddr)
	if err != nil {
		fatal(err)
	}
	if err := redisx.LoadScripts(ctx, rdb); err != nil {
		fatal(err)
	}
	metrics.Register(metrics.OrdersTotal, metrics.OSRMSeconds)

	store := pgstore.New(pool)
	fl := redisx.NewFleet(rdb)
	router := osrm.NewClient(cfg.OSRMURL)
	router.Observe = func(op string, d time.Duration) { metrics.OSRMSeconds.WithLabelValues(op).Observe(d.Seconds()) }
	var surge orders.SurgeSource = redisx.Surge{C: rdb}
	if config.Bool("FIXED_SURGE", false) {
		surge = orders.FixedSurge(1)
	}
	svc := &orders.Service{
		Store: store, Quotes: redisx.Quotes{C: rdb}, Surge: surge, Router: router,
		Indexer: h3index.Select(cfg.Index, geo.NagpurBBox.Center().Lat), Clock: clock.Real{}, IDs: ids.Crypto{},
		QuoteTTL: config.Duration("QUOTE_TTL", 2*time.Minute), OrderTTL: config.Duration("ORDER_TTL", 120*time.Second),
	}
	notify := func(v any) {
		if err := redisx.Publish(ctx, rdb, redisx.ChanDriverOffers, v); err != nil {
			slog.Warn("notify driver", "err", err)
		}
	}

	go expiryLoop(ctx, store)
	go redisx.Subscribe(ctx, rdb, redisx.ChanDriverEvents, func(b []byte) { handleDriverEvent(ctx, store, fl, b) })

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/quotes", func(w http.ResponseWriter, r *http.Request) {
		var req orders.QuoteRequest
		if err := httpx.Decode(r, &req); err != nil {
			httpx.DomainError(w, err)
			return
		}
		q, err := svc.Quote(r.Context(), req)
		if err != nil {
			httpx.DomainError(w, err)
			return
		}
		metrics.OrdersTotal.WithLabelValues("quoted").Inc()
		httpx.JSON(w, http.StatusOK, q)
	})
	mux.HandleFunc("POST /v1/orders", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			QuoteID    string `json:"quote_id"`
			CustomerID int64  `json:"customer_id"`
		}
		if err := httpx.Decode(r, &req); err != nil {
			httpx.DomainError(w, err)
			return
		}
		if !ids.Valid(req.QuoteID) {
			httpx.Error(w, http.StatusBadRequest, "quote_id must be a UUID")
			return
		}
		o, err := svc.PlaceOrder(r.Context(), req.QuoteID, req.CustomerID)
		if err != nil {
			httpx.DomainError(w, err)
			return
		}
		metrics.OrdersTotal.WithLabelValues("created").Inc()
		httpx.JSON(w, http.StatusCreated, o)
	})
	mux.HandleFunc("GET /v1/orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !ids.Valid(id) {
			httpx.Error(w, http.StatusBadRequest, "id must be a UUID")
			return
		}
		o, err := store.GetOrder(r.Context(), id)
		if err != nil {
			httpx.DomainError(w, err)
			return
		}
		resp := map[string]any{"order": o}
		if t, err := store.TripByOrder(r.Context(), id); err == nil {
			resp["trip"] = t
		}
		httpx.JSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /v1/orders/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !ids.Valid(id) {
			httpx.Error(w, http.StatusBadRequest, "id must be a UUID")
			return
		}
		o, trip, closed, err := store.CancelOrder(r.Context(), id, time.Now())
		if err != nil {
			httpx.DomainError(w, err)
			return
		}
		if closed != nil { // driver was holding an offer for this order
			_ = fl.Release(r.Context(), closed.DriverID, id)
			notify(map[string]any{"type": "offer_cancelled", "driver_id": closed.DriverID, "offer_id": closed.ID, "order_id": id})
		}
		if trip != nil {
			_ = fl.EndTrip(r.Context(), trip.DriverID)
			notify(map[string]any{"type": "trip_cancelled", "driver_id": trip.DriverID, "trip_id": trip.ID, "order_id": id})
		}
		metrics.OrdersTotal.WithLabelValues("cancelled").Inc()
		httpx.JSON(w, http.StatusOK, o)
	})
	mux.HandleFunc("GET /v1/trips/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !ids.Valid(id) {
			httpx.Error(w, http.StatusBadRequest, "id must be a UUID")
			return
		}
		t, err := store.GetTrip(r.Context(), id)
		if err != nil {
			httpx.DomainError(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, t)
	})
	mux.Handle("GET /metrics", metrics.Handler())
	httpx.Health(mux, func(c context.Context) error { return pool.Ping(c) })

	if err := httpx.Serve(ctx, cfg.HTTPAddr, httpx.Middleware(mux)); err != nil {
		fatal(err)
	}
}

// expiryLoop: SEARCHING orders with no match within ORDER_TTL become EXPIRED.
func expiryLoop(ctx context.Context, store *pgstore.Store) {
	t := time.NewTicker(config.Duration("EXPIRY_INTERVAL", 5*time.Second))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			exp, err := store.ExpireOrders(ctx, time.Now())
			if err != nil {
				slog.Warn("expire", "err", err)
				continue
			}
			metrics.OrdersTotal.WithLabelValues("expired").Add(float64(len(exp)))
		}
	}
}

func handleDriverEvent(ctx context.Context, store *pgstore.Store, fl *redisx.Fleet, b []byte) {
	var ev redisx.DriverEvent
	if json.Unmarshal(b, &ev) != nil || ev.Type != "trip_event" {
		return
	}
	tripID := ev.TripID
	if tripID == "" && ev.OrderID != "" {
		t, err := store.TripByOrder(ctx, ev.OrderID)
		if err != nil {
			return
		}
		tripID = t.ID
	}
	if !ids.Valid(tripID) {
		return
	}
	cur, err := store.GetTrip(ctx, tripID)
	if err != nil || cur.DriverID != ev.DriverID {
		return // unknown trip or not this driver's trip
	}
	to := orders.TripStatus(ev.Event)
	t, err := store.AdvanceTrip(ctx, tripID, to, time.Now())
	if err != nil {
		if !errors.Is(err, orders.ErrIllegalTransition) {
			slog.Warn("trip event", "trip", tripID, "event", ev.Event, "err", err)
		}
		return
	}
	switch to {
	case orders.TripDelivered:
		metrics.OrdersTotal.WithLabelValues("delivered").Inc()
		_ = fl.EndTrip(ctx, t.DriverID)
	case orders.TripCancelled:
		metrics.OrdersTotal.WithLabelValues("trip_cancelled").Inc()
		_ = fl.EndTrip(ctx, t.DriverID)
	}
}

func fatal(err error) {
	slog.Error("fatal", "err", err)
	os.Exit(1)
}
