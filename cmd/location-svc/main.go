// Command location-svc ingests driver pings (WebSocket stream or HTTP
// batches), indexes drivers by H3 res-8 cell in Redis via move_driver.lua,
// publishes raw pings to Kafka for history-writer, and relays offers to
// driver WebSocket connections.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"swiftdispatch/internal/config"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/h3index"
	"swiftdispatch/internal/httpx"
	"swiftdispatch/internal/kafkax"
	"swiftdispatch/internal/metrics"
	"swiftdispatch/internal/redisx"
)

func main() {
	httpx.SetupLogging("location-svc")
	cfg := config.LoadCommon(":8081")
	ctx, stop := httpx.SignalContext()
	defer stop()

	rdb, err := redisx.Connect(ctx, cfg.RedisAddr)
	if err != nil {
		fatal(err)
	}
	if err := redisx.LoadScripts(ctx, rdb); err != nil {
		fatal(err)
	}
	prod, err := kafkax.NewProducer(cfg.KafkaBrokers, kafkax.TopicDriverLocations, config.Int("KAFKA_MAX_BUFFERED", 200000))
	if err != nil {
		fatal(err)
	}
	prod.OnErr = func(err error) { metrics.PingsDropped.WithLabelValues("kafka_error").Inc() }
	prod.OnDrop = func() { metrics.PingsDropped.WithLabelValues("kafka_backpressure").Inc() }
	defer prod.Close(context.Background())

	metrics.Register(metrics.PingsTotal, metrics.PingsCoalesced, metrics.PingsDropped, metrics.PingIngestSeconds, metrics.WSConnections)

	ing := &ingestor{
		fleet: redisx.NewFleet(rdb), producer: prod, indexer: h3index.Select(cfg.Index, geo.NagpurBBox.Center().Lat),
		pending: map[int64]pendingPing{}, notify: make(chan struct{}, 1),
		batch: config.Int("INGEST_BATCH", 500),
	}
	for i := 0; i < config.Int("INGEST_WORKERS", 8); i++ {
		go ing.worker(ctx)
	}

	h := &hub{drivers: map[int64]*wsConn{}, fleets: map[*wsConn]bool{}, ing: ing, publish: func(ev redisx.DriverEvent) {
		if err := redisx.Publish(ctx, rdb, redisx.ChanDriverEvents, ev); err != nil {
			slog.Warn("publish driver event", "err", err)
		}
	}}
	go redisx.Subscribe(ctx, rdb, redisx.ChanDriverOffers, h.deliver)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/driver/pings", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Pings []redisx.Ping `json:"pings"`
		}
		if err := httpx.Decode(r, &body); err != nil {
			httpx.Error(w, http.StatusBadRequest, err.Error())
			return
		}
		n := ing.submit(body.Pings)
		httpx.JSON(w, http.StatusAccepted, map[string]int{"accepted": n})
	})
	mux.HandleFunc("GET /v1/driver/stream", h.serveWS)
	mux.Handle("GET /metrics", metrics.Handler())
	httpx.Health(mux, func(c context.Context) error { return rdb.Ping(c).Err() })

	if err := httpx.Serve(ctx, cfg.HTTPAddr, httpx.Middleware(mux)); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	slog.Error("fatal", "err", err)
	os.Exit(1)
}

// ---- ingestion with per-driver coalescing -----------------------------------

type pendingPing struct {
	p        redisx.Ping
	received time.Time
}

// ingestor keeps at most one pending ping per driver. If a driver sends a
// newer ping before the previous one was written to Redis (we are
// backlogged), the old one is replaced: only the latest location matters.
type ingestor struct {
	fleet    *redisx.Fleet
	producer *kafkax.Producer
	indexer  geo.Indexer
	batch    int

	mu      sync.Mutex
	pending map[int64]pendingPing
	queue   []int64 // driver ids in arrival order (each at most once)
	notify  chan struct{}
}

func validPing(p redisx.Ping) bool {
	return p.DriverID > 0 && p.Lat >= -90 && p.Lat <= 90 && p.Lng >= -180 && p.Lng <= 180 && !(p.Lat == 0 && p.Lng == 0)
}

func (in *ingestor) submit(pings []redisx.Ping) int {
	now := time.Now()
	accepted := 0
	ctx := context.Background()
	in.mu.Lock()
	for _, p := range pings {
		if !validPing(p) {
			metrics.PingsDropped.WithLabelValues("invalid").Inc()
			continue
		}
		if p.TS == 0 {
			p.TS = now.UnixMilli()
		}
		accepted++
		if old, ok := in.pending[p.DriverID]; ok {
			metrics.PingsCoalesced.Inc()
			if p.TS < old.p.TS {
				continue // out-of-order older ping
			}
			if p.Status == "" {
				p.Status = old.p.Status // keep a pending online/offline change
			}
			if p.VehicleType == "" {
				p.VehicleType = old.p.VehicleType
			}
			in.pending[p.DriverID] = pendingPing{p: p, received: old.received}
		} else {
			in.pending[p.DriverID] = pendingPing{p: p, received: now}
			in.queue = append(in.queue, p.DriverID)
		}
	}
	in.mu.Unlock()
	metrics.PingsTotal.Add(float64(accepted))
	// raw pings to Kafka (non-blocking; dropped under backpressure)
	for _, p := range pings {
		if !validPing(p) {
			continue
		}
		b, _ := json.Marshal(p)
		in.producer.TryPublish(ctx, []byte(strconv.FormatInt(p.DriverID, 10)), b)
	}
	select {
	case in.notify <- struct{}{}:
	default:
	}
	return accepted
}

func (in *ingestor) take() []pendingPing {
	in.mu.Lock()
	defer in.mu.Unlock()
	n := min(in.batch, len(in.queue))
	out := make([]pendingPing, 0, n)
	for _, id := range in.queue[:n] {
		out = append(out, in.pending[id])
		delete(in.pending, id)
	}
	in.queue = in.queue[n:]
	if len(in.queue) == 0 {
		in.queue = nil // release backing array
	}
	return out
}

func (in *ingestor) worker(ctx context.Context) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-in.notify:
		case <-tick.C:
		}
		for {
			batch := in.take()
			if len(batch) == 0 {
				break
			}
			pings := make([]redisx.Ping, len(batch))
			for i, b := range batch {
				p := b.p
				p.Cell8 = in.indexer.Cell(geo.Point{Lat: p.Lat, Lng: p.Lng}, geo.ResDriver)
				pings[i] = p
			}
			if err := in.fleet.MoveBatch(ctx, pings); err != nil {
				slog.Warn("redis move batch failed", "err", err, "n", len(pings))
				metrics.PingsDropped.WithLabelValues("redis_error").Add(float64(len(pings)))
				time.Sleep(200 * time.Millisecond)
				continue
			}
			now := time.Now()
			for _, b := range batch {
				metrics.PingIngestSeconds.Observe(now.Sub(b.received).Seconds())
			}
		}
	}
}

// ---- WebSocket hub ------------------------------------------------------------

var upgrader = websocket.Upgrader{
	ReadBufferSize: 4096, WriteBufferSize: 4096,
	CheckOrigin: func(*http.Request) bool { return true },
}

type wsConn struct {
	c    *websocket.Conn
	send chan []byte
}

func (w *wsConn) writer() {
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case msg, ok := <-w.send:
			if !ok {
				return
			}
			w.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := w.c.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ping.C:
			w.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := w.c.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

type hub struct {
	mu      sync.RWMutex
	drivers map[int64]*wsConn // single-driver connections
	fleets  map[*wsConn]bool  // simulator "fleet" connections (all offers)
	ing     *ingestor
	publish func(redisx.DriverEvent)
}

// inbound is any message a driver (or the fleet simulator) sends.
type inbound struct {
	Type        string        `json:"type"`
	DriverID    int64         `json:"driver_id"`
	Lat         float64       `json:"lat"`
	Lng         float64       `json:"lng"`
	Speed       float64       `json:"speed"`
	TS          int64         `json:"ts"`
	VehicleType string        `json:"vehicle_type"`
	Status      string        `json:"status"`
	Pings       []redisx.Ping `json:"pings"`
	OfferID     string        `json:"offer_id"`
	Accept      bool          `json:"accept"`
	TripID      string        `json:"trip_id"`
	OrderID     string        `json:"order_id"`
	Event       string        `json:"event"`
}

func (h *hub) serveWS(w http.ResponseWriter, r *http.Request) {
	fleet := r.URL.Query().Get("fleet") != ""
	driverID, _ := strconv.ParseInt(r.URL.Query().Get("driver_id"), 10, 64)
	if !fleet && driverID <= 0 {
		httpx.Error(w, http.StatusBadRequest, "driver_id or fleet=1 required")
		return
	}
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(8 << 20)
	conn := &wsConn{c: c, send: make(chan []byte, 4096)}
	h.mu.Lock()
	if fleet {
		h.fleets[conn] = true
	} else {
		if old := h.drivers[driverID]; old != nil {
			old.c.Close()
		}
		h.drivers[driverID] = conn
	}
	h.mu.Unlock()
	metrics.WSConnections.Inc()
	go conn.writer()
	defer func() {
		h.mu.Lock()
		if fleet {
			delete(h.fleets, conn)
		} else if h.drivers[driverID] == conn {
			delete(h.drivers, driverID)
		}
		h.mu.Unlock()
		close(conn.send)
		c.Close()
		metrics.WSConnections.Dec()
	}()
	c.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.SetPongHandler(func(string) error { return c.SetReadDeadline(time.Now().Add(60 * time.Second)) })
	for {
		_, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		c.SetReadDeadline(time.Now().Add(60 * time.Second))
		var m inbound
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if !fleet {
			m.DriverID = driverID
			for i := range m.Pings {
				m.Pings[i].DriverID = driverID
			}
		}
		h.handle(m)
	}
}

func (h *hub) handle(m inbound) {
	switch m.Type {
	case "ping":
		h.ing.submit([]redisx.Ping{{DriverID: m.DriverID, Lat: m.Lat, Lng: m.Lng, SpeedMps: m.Speed, TS: m.TS, VehicleType: m.VehicleType, Status: m.Status}})
	case "pings":
		h.ing.submit(m.Pings)
	case "offer_response":
		h.publish(redisx.DriverEvent{Type: "offer_response", DriverID: m.DriverID, OfferID: m.OfferID, Accept: m.Accept, TS: m.TS})
	case "trip_event":
		h.publish(redisx.DriverEvent{Type: "trip_event", DriverID: m.DriverID, TripID: m.TripID, OrderID: m.OrderID, Event: m.Event, TS: m.TS})
	}
}

// deliver forwards a message from dispatch/order-svc to the driver's
// connection and to every fleet connection.
func (h *hub) deliver(payload []byte) {
	var head struct {
		DriverID int64 `json:"driver_id"`
	}
	if json.Unmarshal(payload, &head) != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	push := func(c *wsConn) {
		select {
		case c.send <- payload:
		default: // slow consumer: drop (offers time out and are re-dispatched)
		}
	}
	if c := h.drivers[head.DriverID]; c != nil {
		push(c)
	}
	for c := range h.fleets {
		push(c)
	}
}
