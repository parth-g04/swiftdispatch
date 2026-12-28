// Command dispatch-svc runs the matching loop: every tick it batches
// SEARCHING orders per H3 res-6 zone, generates candidates from the Redis
// cell index, fetches one OSRM /table matrix per batch and applies the
// configured strategy (greedy_haversine | greedy_eta | hungarian). The
// strategy can be switched at runtime (PUT /v1/config/dispatch on
// ops-gateway). Several instances can run side by side: each zone is owned
// by exactly one instance through a Redis lease (Phase 8).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/config"
	"swiftdispatch/internal/dispatch"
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
	httpx.SetupLogging("dispatch-svc")
	cfg := config.LoadCommon(":8082")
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
	metrics.Register(metrics.BatchSize, metrics.AssignmentSeconds, metrics.OSRMSeconds, metrics.OffersTotal,
		metrics.PickupETASeconds, metrics.AvailableDrivers, metrics.OpenOrders, metrics.ZonesOwned)

	store := pgstore.New(pool)
	fl := redisx.NewFleet(rdb)
	router := osrm.NewClient(cfg.OSRMURL)
	router.Observe = func(op string, d time.Duration) { metrics.OSRMSeconds.WithLabelValues(op).Observe(d.Seconds()) }
	ix := h3index.Select(cfg.Index, geo.NagpurBBox.Center().Lat)

	base := dispatch.DefaultConfig()
	if s, err := dispatch.ParseStrategy(config.String("STRATEGY", string(base.Strategy))); err == nil {
		base.Strategy = s
	}
	base.BatchWindow = time.Duration(config.Int("BATCH_WINDOW_MS", 2000)) * time.Millisecond
	base.OfferTTL = config.Duration("OFFER_TTL", 15*time.Second)
	base.MaxPickupETA = config.Duration("MAX_PICKUP_ETA", 15*time.Minute)
	live := &liveConfig{store: redisx.ConfigStore{C: rdb}}
	live.cur.Store(&base)
	go live.refresh(ctx, base)

	instance := config.String("INSTANCE_ID", hostname())
	var owns func(string) bool
	if config.Bool("ZONE_LEASES", false) {
		lc := &leaseCache{
			leases: redisx.Leases{C: rdb, Instance: instance, TTL: config.Duration("LEASE_TTL", 10*time.Second)},
			rdb:    rdb, index: config.Int("INSTANCE_INDEX", 0), count: max(1, config.Int("INSTANCE_COUNT", 1)),
			zones: map[string]*leaseState{},
		}
		owns = lc.owns
		go lc.renewLoop(ctx)
		slog.Info("zone leases enabled", "instance", instance, "index", lc.index, "count", lc.count)
	}

	publish := func(v any) {
		if err := redisx.Publish(ctx, rdb, redisx.ChanDriverOffers, v); err != nil {
			slog.Warn("publish", "err", err)
		}
	}
	eng := &dispatch.Engine{
		Store: store, Drivers: fl, Locker: fl, Indexer: ix, Clock: clock.Real{}, IDs: ids.Crypto{},
		ETA:      osrm.NewETACache(router, clock.Real{}, config.Duration("ETA_CACHE_TTL", 30*time.Second)),
		Notifier: notifier(publish),
		Config:   func() dispatch.Config { return *live.cur.Load() },
		OwnsZone: owns,
		OnBatch: func(b dispatch.BatchStats) {
			metrics.BatchSize.Observe(float64(b.Orders))
			if b.Drivers > 0 {
				metrics.AssignmentSeconds.WithLabelValues(string(b.Strategy)).Observe(b.SolverTime.Seconds())
			}
			metrics.OffersTotal.WithLabelValues("sent").Add(float64(b.Offers))
		},
		OnAssigned: func(t orders.Trip) { metrics.PickupETASeconds.Observe(float64(t.PickupETASeconds)) },
	}

	// offer responses from drivers
	go redisx.Subscribe(ctx, rdb, redisx.ChanDriverEvents, func(b []byte) {
		var ev redisx.DriverEvent
		if json.Unmarshal(b, &ev) != nil || ev.Type != "offer_response" || !ids.Valid(ev.OfferID) {
			return
		}
		of, err := store.GetOffer(ctx, ev.OfferID)
		if err != nil || of.DriverID != ev.DriverID {
			return // unknown offer or not this driver's offer
		}
		if owns != nil && !owns(ix.Parent(orderCell(ctx, store, of.OrderID), geo.ResZone)) {
			return // the zone owner handles it
		}
		trip, err := eng.HandleResponse(ctx, ev.OfferID, ev.Accept)
		result := map[string]any{"type": "offer_result", "driver_id": ev.DriverID, "offer_id": ev.OfferID, "order_id": of.OrderID, "ok": err == nil && trip != nil}
		switch {
		case !ev.Accept:
			metrics.OffersTotal.WithLabelValues("declined").Inc()
			return
		case err != nil:
			metrics.OffersTotal.WithLabelValues("late_or_conflict").Inc()
			if errors.Is(err, orders.ErrConflict) {
				if cur, gerr := store.GetOffer(ctx, ev.OfferID); gerr == nil && cur.Status == orders.OfferAccepted {
					return // duplicate delivery; the winner already answered
				}
			}
		default:
			metrics.OffersTotal.WithLabelValues("accepted").Inc()
			result["trip_id"] = trip.ID
		}
		publish(result)
	})

	go func() { // dispatch ticks
		t := time.NewTicker(config.Duration("TICK", 250*time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := eng.Tick(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("tick", "err", err)
				}
			}
		}
	}()
	go func() { // offer timeouts + gauges
		t := time.NewTicker(time.Second)
		defer t.Stop()
		n := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				to, err := eng.SweepTimeouts(ctx)
				if err != nil && ctx.Err() == nil {
					slog.Warn("timeouts", "err", err)
				}
				metrics.OffersTotal.WithLabelValues("timeout").Add(float64(to))
				if n++; n%5 == 0 {
					if _, byVehicle, err := fl.AvailableCounts(ctx); err == nil {
						for _, v := range []string{"2W", "3W", "TRUCK_S", "TRUCK_L"} {
							metrics.AvailableDrivers.WithLabelValues(v).Set(float64(byVehicle[v]))
						}
					}
					if s, err := store.Summary(ctx, time.Now(), time.Minute); err == nil {
						metrics.OpenOrders.Set(float64(s.OpenOrders))
					}
				}
			}
		}
	}()

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.Handler())
	mux.HandleFunc("GET /v1/dispatch/status", func(w http.ResponseWriter, r *http.Request) {
		c := live.cur.Load()
		httpx.JSON(w, http.StatusOK, map[string]any{"instance": instance, "strategy": c.Strategy, "batch_window_ms": c.BatchWindow.Milliseconds()})
	})
	httpx.Health(mux, func(c context.Context) error { return pool.Ping(c) })
	if err := httpx.Serve(ctx, cfg.HTTPAddr, httpx.Middleware(mux)); err != nil {
		fatal(err)
	}
}

func orderCell(ctx context.Context, store *pgstore.Store, orderID string) string {
	o, err := store.GetOrder(ctx, orderID)
	if err != nil {
		return ""
	}
	return o.PickupCell
}

type notifier func(any)

func (n notifier) SendOffer(_ context.Context, m dispatch.OfferMessage) error {
	n(m)
	return nil
}

// liveConfig re-reads config:dispatch from Redis every second so a strategy
// switch takes effect without a restart.
type liveConfig struct {
	store redisx.ConfigStore
	cur   atomic.Pointer[dispatch.Config]
}

func (l *liveConfig) refresh(ctx context.Context, base dispatch.Config) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c, err := l.store.Get(ctx, redisx.DispatchConfig{Strategy: string(base.Strategy), BatchWindowMs: int(base.BatchWindow.Milliseconds())})
		if err != nil {
			continue
		}
		next := base
		if s, err := dispatch.ParseStrategy(c.Strategy); err == nil {
			next.Strategy = s
		}
		next.BatchWindow = time.Duration(c.BatchWindowMs) * time.Millisecond
		if prev := l.cur.Load(); prev.Strategy != next.Strategy || prev.BatchWindow != next.BatchWindow {
			slog.Info("dispatch config changed", "strategy", next.Strategy, "batch_window_ms", c.BatchWindowMs)
		}
		l.cur.Store(&next)
	}
}

// ---- zone leases ---------------------------------------------------------------

type leaseState struct {
	owned     bool
	checked   time.Time
	freeSince time.Time
}

// leaseCache decides zone ownership. Zones hash to a preferred instance
// (fnv(zone) % count == index); the preferred instance grabs the lease
// immediately, any other instance only after the lease has been free for a
// full TTL (failover when the owner died).
type leaseCache struct {
	leases redisx.Leases
	rdb    *redis.Client
	index  int
	count  int
	mu     sync.Mutex
	zones  map[string]*leaseState
}

func (l *leaseCache) preferred(zone string) bool {
	h := fnv.New32a()
	h.Write([]byte(zone))
	return int(h.Sum32()%uint32(l.count)) == l.index
}

func (l *leaseCache) owns(zone string) bool {
	l.mu.Lock()
	st := l.zones[zone]
	if st == nil {
		st = &leaseState{}
		l.zones[zone] = st
	}
	fresh := time.Since(st.checked) < l.leases.TTL/3
	owned := st.owned
	l.mu.Unlock()
	if fresh {
		return owned
	}
	return l.check(zone, st)
}

func (l *leaseCache) check(zone string, st *leaseState) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	now := time.Now()
	try := l.preferred(zone)
	if !try {
		holder, err := l.rdb.Get(ctx, "zone:lease:"+zone).Result()
		switch {
		case err == redis.Nil:
			l.mu.Lock()
			if st.freeSince.IsZero() {
				st.freeSince = now
			}
			try = now.Sub(st.freeSince) >= l.leases.TTL
			l.mu.Unlock()
		case err == nil:
			try = holder == l.leases.Instance // renew our own failover lease
			l.mu.Lock()
			st.freeSince = time.Time{}
			l.mu.Unlock()
		}
	}
	owned := false
	if try {
		ok, err := l.leases.AcquireOrRenew(ctx, zone)
		owned = err == nil && ok
	}
	l.mu.Lock()
	st.owned, st.checked = owned, now
	l.mu.Unlock()
	return owned
}

// renewLoop keeps owned leases alive and publishes the owned-zone gauge.
func (l *leaseCache) renewLoop(ctx context.Context) {
	t := time.NewTicker(l.leases.TTL / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		l.mu.Lock()
		zones := make([]string, 0, len(l.zones))
		for z := range l.zones {
			zones = append(zones, z)
		}
		l.mu.Unlock()
		n := 0
		for _, z := range zones {
			l.mu.Lock()
			st := l.zones[z]
			l.mu.Unlock()
			if l.check(z, st) {
				n++
			}
		}
		metrics.ZonesOwned.Set(float64(n))
	}
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return fmt.Sprintf("dispatch-%d", os.Getpid())
	}
	return h
}

func fatal(err error) {
	slog.Error("fatal", "err", err)
	os.Exit(1)
}
