package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/osrm"
	"swiftdispatch/internal/pricing"
	"swiftdispatch/internal/redisx"
	"swiftdispatch/internal/sim"
)

type liveConfig struct {
	Scenario *sim.Scenario
	API      string
	Speedup  float64
	Router   osrm.Router
	Indexer  geo.Indexer
	Orders   bool
}

// liveMsg is anything the fleet WebSocket pushes to us.
type liveMsg struct {
	Type       string    `json:"type"`
	DriverID   int64     `json:"driver_id"`
	OfferID    string    `json:"offer_id"`
	OrderID    string    `json:"order_id"`
	TripID     string    `json:"trip_id"`
	OK         bool      `json:"ok"`
	ETASeconds int       `json:"eta_s"`
	Pickup     geo.Point `json:"pickup"`
	Dropoff    geo.Point `json:"dropoff"`
}

type scheduled struct {
	at      float64 // simulated seconds since start
	offerID string
	driver  int64
	accept  bool
}

type routeResult struct {
	driver int64
	route  osrm.Route
	gen    int
}

type liveStats struct {
	pingsSent, pingBatchesFailed, quotes, abandoned, orders, orderErrors atomic.Int64
	offers, accepted, declined, results, tripsDone                       atomic.Int64
}

// runLive drives the real services: drivers move on routes and ping
// location-svc over HTTP in batches; offers arrive on one multiplexed
// "fleet" WebSocket; customers request quotes and place orders.
func runLive(ctx context.Context, cfg liveConfig) error {
	sc := cfg.Scenario
	box := sc.BBox()
	driverRng := rand.New(rand.NewSource(sc.Seed + 1))
	decideRng := rand.New(rand.NewSource(sc.Seed + 2))
	demand := sim.NewDemand(sc, rand.New(rand.NewSource(sc.Seed)))
	clk := clock.NewAccelerated(clock.Real{}, sc.Start(), cfg.Speedup)
	start := clk.Now()
	httpc := &http.Client{Timeout: 10 * time.Second}
	var st liveStats

	// --- drivers ---------------------------------------------------------
	log.Printf("live: placing %d drivers (snapping to roads)...", sc.Drivers.Count)
	keys, weights := mixOf(sc.Drivers.VehicleMix)
	drivers := make([]*sim.Driver, sc.Drivers.Count)
	byID := map[int64]*sim.Driver{}
	for i := range drivers {
		p := box.Random(driverRng)
		if driverRng.Float64() < sc.Drivers.HotspotBias {
			if hp, ok := sc.HotspotPoint(driverRng); ok {
				p = hp
			}
		}
		drivers[i] = &sim.Driver{ID: int64(i + 1), VehicleType: pickWeighted(driverRng, keys, weights), Pos: p,
			NextPingAt: driverRng.Float64() * sc.Drivers.PingIntervalS}
		byID[drivers[i].ID] = drivers[i]
	}
	parallel(ctx, 16, len(drivers), func(i int) {
		if q, err := cfg.Router.Nearest(ctx, drivers[i].Pos); err == nil {
			drivers[i].Pos = q
		}
	})

	// --- fleet websocket ---------------------------------------------------
	wsURL := strings.Replace(strings.Replace(cfg.API, "https://", "wss://", 1), "http://", "ws://", 1) + "/v1/driver/stream?fleet=1"
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("connect %s: %w (is the stack running? `make up`)", wsURL, err)
	}
	defer conn.Close()
	var wmu sync.Mutex
	send := func(v any) {
		wmu.Lock()
		defer wmu.Unlock()
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := conn.WriteJSON(v); err != nil {
			log.Printf("ws write: %v", err)
		}
	}
	inbox := make(chan liveMsg, 65536)
	go func() {
		defer close(inbox)
		for {
			var m liveMsg
			if err := conn.ReadJSON(&m); err != nil {
				if ctx.Err() == nil {
					log.Printf("ws read: %v", err)
				}
				return
			}
			select {
			case inbox <- m:
			default:
			}
		}
	}()

	// --- async helpers -------------------------------------------------------
	pingQ := make(chan []redisx.Ping, 64)
	for i := 0; i < 4; i++ {
		go func() {
			for batch := range pingQ {
				if err := postJSON(ctx, httpc, cfg.API+"/v1/driver/pings", map[string]any{"pings": batch}, nil); err != nil {
					st.pingBatchesFailed.Add(1)
					continue
				}
				st.pingsSent.Add(int64(len(batch)))
			}
		}()
	}
	defer close(pingQ)

	routeReq := make(chan func(), 4096)
	routeRes := make(chan routeResult, 4096)
	for i := 0; i < 16; i++ {
		go func() {
			for f := range routeReq {
				f()
			}
		}()
	}
	defer close(routeReq)
	gen := map[int64]int{} // route generation per driver (ignore stale results)
	pendingRoute := map[int64]bool{}
	requestRoute := func(d *sim.Driver, to geo.Point) {
		gen[d.ID]++
		g, id, from := gen[d.ID], d.ID, d.Pos
		pendingRoute[id] = true
		select {
		case routeReq <- func() {
			rt, _ := sim.RouteOrStraight(ctx, cfg.Router, from, to)
			routeRes <- routeResult{driver: id, route: rt, gen: g}
		}:
		default: // routing backlog: fall back to a synthetic route right away
			rt, _ := sim.RouteOrStraight(ctx, osrm.NewSynthetic(box), from, to)
			d.SetRoute(rt)
			delete(pendingRoute, id)
		}
	}

	orderSem := make(chan struct{}, 32)
	placeOrder := func(req sim.OrderRequest) {
		select {
		case orderSem <- struct{}{}:
		default:
			st.orderErrors.Add(1) // API is saturated: count and skip
			return
		}
		go func() {
			defer func() { <-orderSem }()
			var q struct {
				ID              string  `json:"quote_id"`
				SurgeMultiplier float64 `json:"surge_multiplier"`
			}
			if err := postJSON(ctx, httpc, cfg.API+"/v1/quotes", map[string]any{"pickup": req.Pickup, "dropoff": req.Dropoff, "vehicle_type": req.VehicleType}, &q); err != nil {
				st.orderErrors.Add(1)
				return
			}
			st.quotes.Add(1)
			if req.U < pricing.AbandonProbability(q.SurgeMultiplier) {
				st.abandoned.Add(1)
				return
			}
			if err := postJSON(ctx, httpc, cfg.API+"/v1/orders", map[string]any{"quote_id": q.ID, "customer_id": 1 + int64(req.U*1e6)}, nil); err != nil {
				st.orderErrors.Add(1)
				return
			}
			st.orders.Add(1)
		}()
	}

	tripEvent := func(d *sim.Driver, ev string) {
		send(map[string]any{"type": "trip_event", "driver_id": d.ID, "trip_id": d.TripID, "order_id": d.OrderID, "event": ev, "ts": time.Now().UnixMilli()})
	}

	// go online
	online := make([]redisx.Ping, 0, len(drivers))
	for _, d := range drivers {
		online = append(online, redisx.Ping{DriverID: d.ID, Lat: d.Pos.Lat, Lng: d.Pos.Lng, TS: time.Now().UnixMilli(), VehicleType: d.VehicleType, Status: "AVAILABLE"})
	}
	for i := 0; i < len(online); i += 2000 {
		pingQ <- online[i:min(i+2000, len(online))]
	}
	log.Printf("live: %d drivers online, speedup ×%g, API %s — Ctrl+C to stop", len(drivers), cfg.Speedup, cfg.API)

	var due []scheduled
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	report := time.NewTicker(10 * time.Second)
	defer report.Stop()
	lastSim := 0.0
	parked := map[int64]float64{}
	maxSim := sc.DurationMinutes * 60

	for {
		select {
		case <-ctx.Done():
			log.Printf("live: stopping")
			return nil
		case <-report.C:
			log.Printf("live t=%5.0fs pings=%d (failed batches %d) quotes=%d abandoned=%d orders=%d errors=%d offers=%d accepted=%d declined=%d delivered=%d",
				lastSim, st.pingsSent.Load(), st.pingBatchesFailed.Load(), st.quotes.Load(), st.abandoned.Load(), st.orders.Load(), st.orderErrors.Load(),
				st.offers.Load(), st.accepted.Load(), st.declined.Load(), st.tripsDone.Load())
			continue
		case m, ok := <-inbox:
			if !ok {
				return fmt.Errorf("fleet websocket closed")
			}
			d := byID[m.DriverID]
			if d == nil {
				continue
			}
			switch m.Type {
			case "offer":
				st.offers.Add(1)
				d.Phase = sim.PhaseOffered
				d.OrderID, d.Pickup, d.Dropoff, d.PlannedETA = m.OrderID, m.Pickup, m.Dropoff, m.ETASeconds
				if decideRng.Float64() < sc.Drivers.NoResponseProb {
					continue // driver ignores it -> server-side timeout
				}
				delay := sc.Drivers.ResponseDelayMin + decideRng.Float64()*(sc.Drivers.ResponseDelayMax-sc.Drivers.ResponseDelayMin)
				accept := decideRng.Float64() < sim.AcceptProbability(sc.Drivers.AcceptanceBase, sc.Drivers.AcceptanceETAS, m.ETASeconds)
				due = append(due, scheduled{at: lastSim + delay, offerID: m.OfferID, driver: d.ID, accept: accept})
			case "offer_result":
				st.results.Add(1)
				if m.OK && d.Phase == sim.PhaseOffered {
					st.accepted.Add(1)
					d.Phase, d.TripID, d.OrderID = sim.PhaseToPickup, m.TripID, m.OrderID
					requestRoute(d, d.Pickup)
					tripEvent(d, "ARRIVING")
				} else if d.Phase == sim.PhaseOffered {
					d.Phase = sim.PhaseIdle
				}
			case "offer_cancelled", "trip_cancelled":
				d.Phase, d.TripID, d.OrderID = sim.PhaseIdle, "", ""
				gen[d.ID]++
			}
			continue
		case r := <-routeRes:
			if r.gen == gen[r.driver] {
				byID[r.driver].SetRoute(r.route)
				delete(pendingRoute, r.driver)
			}
			continue
		case <-tick.C:
		}

		simSec := clk.Now().Sub(start).Seconds()
		if maxSim > 0 && simSec > maxSim {
			log.Printf("live: scenario duration reached (%.0f min)", sc.DurationMinutes)
			return nil
		}
		dt := simSec - lastSim
		lastSim = simSec
		speedF, _ := sc.Factors(simSec / 60)

		// responses that are due
		keep := due[:0]
		for _, s := range due {
			if s.at > simSec {
				keep = append(keep, s)
				continue
			}
			send(map[string]any{"type": "offer_response", "driver_id": s.driver, "offer_id": s.offerID, "accept": s.accept, "ts": time.Now().UnixMilli()})
			if !s.accept {
				st.declined.Add(1)
				if d := byID[s.driver]; d.Phase == sim.PhaseOffered {
					d.Phase = sim.PhaseIdle
				}
			}
		}
		due = keep

		// new demand
		if cfg.Orders {
			for _, req := range demand.Step(simSec/60, dt) {
				placeOrder(req)
			}
		}

		// movement + pings
		var pings []redisx.Ping
		for _, d := range drivers {
			switch d.Phase {
			case sim.PhaseIdle, sim.PhaseOffered:
				if !d.HasRoute() && !pendingRoute[d.ID] && d.Phase == sim.PhaseIdle && simSec >= parked[d.ID] {
					if driverRng.Float64() < sc.Drivers.ParkProb {
						parked[d.ID] = simSec + 60 + driverRng.Float64()*240
					} else {
						requestRoute(d, sc.WanderTarget(driverRng, d.Pos))
					}
				}
				d.Advance(dt, speedF)
			case sim.PhaseToPickup:
				if d.Advance(dt, speedF) {
					d.Phase = sim.PhaseAtPickup
					parked[d.ID] = simSec + sc.Drivers.PickupDwellS
					tripEvent(d, "ARRIVED")
				}
			case sim.PhaseAtPickup:
				if simSec >= parked[d.ID] {
					tripEvent(d, "PICKED_UP")
					d.Phase = sim.PhaseToDropoff
					requestRoute(d, d.Dropoff)
				}
			case sim.PhaseToDropoff:
				if d.Advance(dt, speedF) {
					tripEvent(d, "DELIVERED")
					st.tripsDone.Add(1)
					d.Phase, d.TripID, d.OrderID = sim.PhaseIdle, "", ""
				}
			}
			if simSec >= d.NextPingAt {
				d.NextPingAt = simSec + sc.Drivers.PingIntervalS
				pings = append(pings, redisx.Ping{DriverID: d.ID, Lat: d.Pos.Lat, Lng: d.Pos.Lng, SpeedMps: d.SpeedMps(speedF), TS: time.Now().UnixMilli()})
			}
		}
		for i := 0; i < len(pings); i += 2000 {
			select {
			case pingQ <- pings[i:min(i+2000, len(pings))]:
			default:
				st.pingBatchesFailed.Add(1) // ingest is behind; drop (next ping supersedes)
			}
		}
	}
}

func postJSON(ctx context.Context, c *http.Client, url string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: http %d", url, resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func parallel(ctx context.Context, workers, n int, f func(i int)) {
	var wg sync.WaitGroup
	idx := make(chan int)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				f(i)
			}
		}()
	}
	for i := 0; i < n && ctx.Err() == nil; i++ {
		idx <- i
	}
	close(idx)
	wg.Wait()
}

func mixOf(m map[string]float64) ([]string, []float64) {
	keys := make([]string, 0, len(m))
	for _, k := range pricing.VehicleTypes {
		if m[k] > 0 {
			keys = append(keys, k)
		}
	}
	w := make([]float64, len(keys))
	for i, k := range keys {
		w[i] = m[k]
	}
	return keys, w
}

func pickWeighted(rng *rand.Rand, keys []string, w []float64) string {
	total := 0.0
	for _, x := range w {
		total += x
	}
	x := rng.Float64() * total
	for i, k := range keys {
		if x < w[i] {
			return k
		}
		x -= w[i]
	}
	return keys[len(keys)-1]
}
