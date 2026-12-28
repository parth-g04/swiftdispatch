// Command ops-gateway feeds the live operations map: WS /v1/ops/stream
// pushes sampled driver positions (snapshot, then 1 Hz deltas), open
// orders, recent assignment arcs, surge cells and KPIs. It also serves
// GET /v1/metrics/summary, GET|PUT /v1/config/dispatch (runtime strategy
// switch) and GET /v1/ops/invariants.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"swiftdispatch/internal/config"
	"swiftdispatch/internal/dispatch"
	"swiftdispatch/internal/fleet"
	"swiftdispatch/internal/httpx"
	"swiftdispatch/internal/metrics"
	"swiftdispatch/internal/ops"
	"swiftdispatch/internal/orders/pgstore"
	"swiftdispatch/internal/redisx"
)

func main() {
	httpx.SetupLogging("ops-gateway")
	cfg := config.LoadCommon(":8085")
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
	metrics.Register(metrics.WSConnections, metrics.MatchRate)

	g := &gateway{
		store: pgstore.New(pool), fleet: redisx.NewFleet(rdb), surge: redisx.Surge{C: rdb}, cfgStore: redisx.ConfigStore{C: rdb},
		maxDrivers: config.Int("OPS_MAX_DRIVERS", 20000), clients: map[chan *ops.World]bool{},
		defaults: redisx.DispatchConfig{Strategy: config.String("STRATEGY", "hungarian"), BatchWindowMs: config.Int("BATCH_WINDOW_MS", 2000)},
	}
	go g.loop(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ops/stream", g.serveWS)
	mux.HandleFunc("GET /v1/metrics/summary", func(w http.ResponseWriter, r *http.Request) {
		s, err := g.store.Summary(r.Context(), time.Now(), 15*time.Minute)
		if err != nil {
			httpx.DomainError(w, err)
			return
		}
		_, byVehicle, _ := g.fleet.AvailableCounts(r.Context())
		httpx.JSON(w, http.StatusOK, map[string]any{"summary": s, "available_by_vehicle": byVehicle})
	})
	mux.HandleFunc("GET /v1/config/dispatch", func(w http.ResponseWriter, r *http.Request) {
		c, err := g.cfgStore.Get(r.Context(), g.defaults)
		if err != nil {
			httpx.DomainError(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, c)
	})
	mux.HandleFunc("PUT /v1/config/dispatch", func(w http.ResponseWriter, r *http.Request) {
		cur, _ := g.cfgStore.Get(r.Context(), g.defaults)
		var req struct {
			Strategy      *string `json:"strategy"`
			BatchWindowMs *int    `json:"batch_window_ms"`
		}
		if err := httpx.Decode(r, &req); err != nil {
			httpx.Error(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Strategy != nil {
			if _, err := dispatch.ParseStrategy(*req.Strategy); err != nil {
				httpx.Error(w, http.StatusBadRequest, err.Error())
				return
			}
			cur.Strategy = *req.Strategy
		}
		if req.BatchWindowMs != nil {
			if *req.BatchWindowMs < 100 || *req.BatchWindowMs > 30000 {
				httpx.Error(w, http.StatusBadRequest, "batch_window_ms must be between 100 and 30000")
				return
			}
			cur.BatchWindowMs = *req.BatchWindowMs
		}
		if err := g.cfgStore.Set(r.Context(), cur); err != nil {
			httpx.DomainError(w, err)
			return
		}
		slog.Info("dispatch config updated", "strategy", cur.Strategy, "batch_window_ms", cur.BatchWindowMs)
		httpx.JSON(w, http.StatusOK, cur)
	})
	mux.HandleFunc("GET /v1/ops/invariants", func(w http.ResponseWriter, r *http.Request) {
		bad, err := g.store.Invariants(r.Context())
		if err != nil {
			httpx.DomainError(w, err)
			return
		}
		if bad == nil {
			bad = []string{}
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"ok": len(bad) == 0, "violations": bad})
	})
	mux.Handle("GET /metrics", metrics.Handler())
	httpx.Health(mux, func(c context.Context) error { return pool.Ping(c) })
	if err := httpx.Serve(ctx, cfg.HTTPAddr, httpx.Middleware(mux)); err != nil {
		fatal(err)
	}
}

type gateway struct {
	store      *pgstore.Store
	fleet      *redisx.Fleet
	surge      redisx.Surge
	cfgStore   redisx.ConfigStore
	defaults   redisx.DispatchConfig
	maxDrivers int

	mu      sync.Mutex
	clients map[chan *ops.World]bool
}

// loop builds the shared World once per second and fans it out.
func (g *gateway) loop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var kpi ops.KPI
	var lastSlow time.Time
	world := &ops.World{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		g.mu.Lock()
		n := len(g.clients)
		g.mu.Unlock()
		if n == 0 {
			continue
		}
		now := time.Now()
		w, err := g.build(ctx, now, world, &kpi, now.Sub(lastSlow) >= 5*time.Second)
		if err != nil {
			slog.Warn("ops frame", "err", err)
			continue
		}
		if now.Sub(lastSlow) >= 5*time.Second {
			lastSlow = now
		}
		world = w
		g.mu.Lock()
		for ch := range g.clients {
			select {
			case ch <- w:
			default: // client is behind; it will get the next frame
			}
		}
		g.mu.Unlock()
	}
}

func (g *gateway) build(ctx context.Context, now time.Time, prev *ops.World, kpi *ops.KPI, slow bool) (*ops.World, error) {
	ids, err := g.fleet.OnlineIDs(ctx)
	if err != nil {
		return nil, err
	}
	var all []ops.DriverPos
	pos := map[int64][2]float64{}
	onTrip := 0
	for start := 0; start < len(ids); start += 2000 {
		ds, err := g.fleet.Drivers(ctx, ids[start:min(start+2000, len(ids))])
		if err != nil {
			return nil, err
		}
		for _, d := range ds {
			if d.Status == fleet.Offline {
				continue
			}
			if d.Status == fleet.OnTrip {
				onTrip++
			}
			all = append(all, ops.DriverPos{ID: d.ID, Lng: float32(d.Pos.Lng), Lat: float32(d.Pos.Lat), Status: ops.StatusCode(d.Status)})
			pos[d.ID] = [2]float64{d.Pos.Lng, d.Pos.Lat}
		}
	}
	w := &ops.World{TS: now.UnixMilli(), Drivers: ops.Sample(all, g.maxDrivers), Surge: prev.Surge, KPI: prev.KPI, Config: prev.Config}

	open, err := g.store.OpenOrders(ctx, 3000)
	if err != nil {
		return nil, err
	}
	for _, o := range open {
		w.Orders = append(w.Orders, ops.Order{ID: o.ID, Lng: o.Lng, Lat: o.Lat, Status: o.Status, VT: o.VehicleType})
	}
	as, err := g.store.AssignmentsSince(ctx, now.Add(-5*time.Second))
	if err != nil {
		return nil, err
	}
	for _, a := range as {
		from, ok := pos[a.DriverID]
		if !ok {
			continue
		}
		w.Arcs = append(w.Arcs, ops.Arc{OrderID: a.OrderID, DriverID: a.DriverID, From: from,
			To: [2]float64{a.PickupLng, a.PickupLat}, ETA: a.ETASeconds, AtMs: a.AssignedAt.UnixMilli()})
	}

	if slow || prev.TS == 0 {
		if cells, err := g.surge.All(ctx); err == nil {
			w.Surge = cells
		}
		if c, err := g.cfgStore.Get(ctx, g.defaults); err == nil {
			w.Config = ops.Config{Strategy: c.Strategy, BatchWindowMs: c.BatchWindowMs}
		}
		if s, err := g.store.Summary(ctx, now, 15*time.Minute); err == nil {
			_, byVehicle, _ := g.fleet.AvailableCounts(ctx)
			avail := 0
			for _, n := range byVehicle {
				avail += n
			}
			*kpi = ops.KPI{OpenOrders: s.OpenOrders, AvailableDrivers: avail, MatchRate: s.MatchRate,
				AvgPickupETAS: s.AvgPickupETAS, P90PickupETAS: s.P90PickupETAS, OrdersLast15m: s.OrdersCreated, ByVehicle: byVehicle}
			metrics.MatchRate.Set(s.MatchRate)
		}
	}
	kpi.OnlineDrivers = len(all)
	kpi.OnTripDrivers = onTrip
	kpi.OpenOrders = len(open)
	w.KPI = *kpi
	return w, nil
}

var upgrader = websocket.Upgrader{ReadBufferSize: 1024, WriteBufferSize: 64 * 1024, CheckOrigin: func(*http.Request) bool { return true }}

func (g *gateway) serveWS(w http.ResponseWriter, r *http.Request) {
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	ch := make(chan *ops.World, 1)
	g.mu.Lock()
	g.clients[ch] = true
	g.mu.Unlock()
	metrics.WSConnections.Inc()
	defer func() {
		g.mu.Lock()
		delete(g.clients, ch)
		g.mu.Unlock()
		metrics.WSConnections.Dec()
	}()
	done := make(chan struct{})
	go func() { // reader: detect close, answer pings
		defer close(done)
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}()
	client := ops.NewClient()
	for {
		select {
		case <-done:
			return
		case world := <-ch:
			f := client.Next(world)
			b, err := json.Marshal(f)
			if err != nil {
				slog.Warn("marshal frame", "err", err)
				return
			}
			c.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := c.WriteMessage(websocket.TextMessage, b); err != nil {
				return
			}
		}
	}
}

func fatal(err error) {
	slog.Error("fatal", "err", err)
	os.Exit(1)
}
