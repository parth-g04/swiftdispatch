// Package redisx is the Redis implementation of the live driver state
// (fleet.Index + fleet.Locker), quotes, surge state, dispatch config, zone
// leases and the pub/sub bus. Every multi-key update goes through a Lua
// script from scripts/lua (AGENTS.md rule 3).
package redisx

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"swiftdispatch/internal/fleet"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/orders"
	"swiftdispatch/internal/pricing"
	"swiftdispatch/scripts/lua"
)

// Pub/sub channels.
const (
	ChanDriverOffers = "driver-offers" // dispatch -> location-svc -> driver WS
	ChanDriverEvents = "driver-events" // driver WS -> location-svc -> dispatch/order-svc
)

// Connect retries until Redis answers or ctx ends (containers start in any order).
func Connect(ctx context.Context, addr string) (*redis.Client, error) {
	c := redis.NewClient(&redis.Options{Addr: addr, PoolSize: 64})
	for {
		err := c.Ping(ctx).Err()
		if err == nil {
			return c, nil
		}
		slog.Warn("waiting for redis", "addr", addr, "err", err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("redis %s: %w", addr, err)
		case <-time.After(time.Second):
		}
	}
}

func drvKey(id int64) string  { return "drv:" + strconv.FormatInt(id, 10) }
func lockKey(id int64) string { return "drv:lock:" + strconv.FormatInt(id, 10) }
func cellKey(vehicle, cell string) string {
	return "cell:" + vehicle + ":" + cell
}

var (
	scriptMove    = redis.NewScript(lua.MoveDriver)
	scriptLock    = redis.NewScript(lua.OfferLock)
	scriptRelease = redis.NewScript(lua.ReleaseDriver)
	scriptStart   = redis.NewScript(lua.StartTrip)
	scriptEnd     = redis.NewScript(lua.EndTrip)
	scriptLease   = redis.NewScript(lua.Lease)
	scriptSurge   = redis.NewScript(lua.SurgeSet)
)

// Ping is one location update.
type Ping struct {
	DriverID    int64   `json:"driver_id"`
	Lat         float64 `json:"lat"`
	Lng         float64 `json:"lng"`
	SpeedMps    float64 `json:"speed"`
	TS          int64   `json:"ts"` // unix ms
	VehicleType string  `json:"vehicle_type,omitempty"`
	Status      string  `json:"status,omitempty"` // OFFLINE|AVAILABLE to change, empty to keep
	Cell8       string  `json:"cell8,omitempty"`
}

// Fleet implements fleet.Index and fleet.Locker on Redis.
type Fleet struct {
	C *redis.Client
}

func NewFleet(c *redis.Client) *Fleet { return &Fleet{C: c} }

// MoveBatch applies many pings in one pipeline of EVALSHA calls. If Redis
// lost its script cache (restart), scripts are reloaded and the batch is
// retried once.
func (f *Fleet) MoveBatch(ctx context.Context, pings []Ping) error {
	if len(pings) == 0 {
		return nil
	}
	run := func() error {
		pipe := f.C.Pipeline()
		for _, p := range pings {
			pipe.EvalSha(ctx, scriptMove.Hash(), []string{drvKey(p.DriverID)},
				p.DriverID, strconv.FormatFloat(p.Lat, 'f', 6, 64), strconv.FormatFloat(p.Lng, 'f', 6, 64),
				p.Cell8, p.VehicleType, p.Status, p.TS)
		}
		_, err := pipe.Exec(ctx)
		return err
	}
	err := run()
	if err != nil && strings.Contains(err.Error(), "NOSCRIPT") {
		if err := scriptMove.Load(ctx, f.C).Err(); err != nil {
			return err
		}
		err = run()
	}
	return err
}

// LoadScripts preloads every script (call at startup).
func LoadScripts(ctx context.Context, c *redis.Client) error {
	for _, s := range []*redis.Script{scriptMove, scriptLock, scriptRelease, scriptStart, scriptEnd, scriptLease, scriptSurge} {
		if err := s.Load(ctx, c).Err(); err != nil {
			return err
		}
	}
	return nil
}

func parseDriver(id int64, vals []interface{}) (fleet.Driver, bool) {
	// fields: lat, lng, cell8, vehicle_type, status, updated_at
	if len(vals) < 6 || vals[0] == nil {
		return fleet.Driver{}, false
	}
	str := func(i int) string {
		s, _ := vals[i].(string)
		return s
	}
	lat, _ := strconv.ParseFloat(str(0), 64)
	lng, _ := strconv.ParseFloat(str(1), 64)
	ms, _ := strconv.ParseInt(str(5), 10, 64)
	return fleet.Driver{
		ID: id, Pos: geo.Point{Lat: lat, Lng: lng}, Cell: str(2), VehicleType: str(3),
		Status: fleet.Status(str(4)), UpdatedAt: time.UnixMilli(ms),
	}, true
}

var driverFields = []string{"lat", "lng", "cell8", "vehicle_type", "status", "updated_at"}

// Drivers loads many driver hashes in one pipeline.
func (f *Fleet) Drivers(ctx context.Context, ids []int64) ([]fleet.Driver, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	pipe := f.C.Pipeline()
	cmds := make([]*redis.SliceCmd, len(ids))
	for i, id := range ids {
		cmds[i] = pipe.HMGet(ctx, drvKey(id), driverFields...)
	}
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, err
	}
	out := make([]fleet.Driver, 0, len(ids))
	for i, c := range cmds {
		if d, ok := parseDriver(ids[i], c.Val()); ok {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *Fleet) AvailableInCells(ctx context.Context, vehicle string, cells []string) ([]fleet.Driver, error) {
	if len(cells) == 0 {
		return nil, nil
	}
	pipe := f.C.Pipeline()
	cmds := make([]*redis.StringSliceCmd, len(cells))
	for i, c := range cells {
		cmds[i] = pipe.SMembers(ctx, cellKey(vehicle, c))
	}
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, err
	}
	var ids []int64
	for _, c := range cmds {
		for _, s := range c.Val() {
			if id, err := strconv.ParseInt(s, 10, 64); err == nil {
				ids = append(ids, id)
			}
		}
	}
	ds, err := f.Drivers(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := ds[:0]
	for _, d := range ds {
		if d.Status == fleet.Available {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *Fleet) runInt(ctx context.Context, s *redis.Script, keys []string, args ...interface{}) (int64, error) {
	return s.Run(ctx, f.C, keys, args...).Int64()
}

func (f *Fleet) LockForOffer(ctx context.Context, id int64, orderID string, ttl time.Duration) (bool, error) {
	n, err := f.runInt(ctx, scriptLock, []string{drvKey(id), lockKey(id)}, id, orderID, ttl.Milliseconds())
	return n == 1, err
}

func (f *Fleet) Release(ctx context.Context, id int64, orderID string) error {
	_, err := f.runInt(ctx, scriptRelease, []string{drvKey(id), lockKey(id)}, id, orderID)
	return err
}

func (f *Fleet) StartTrip(ctx context.Context, id int64, orderID string) error {
	n, err := f.runInt(ctx, scriptStart, []string{drvKey(id), lockKey(id)}, id, orderID)
	if err != nil {
		return err
	}
	if n != 1 {
		return fleet.ErrWrongState
	}
	return nil
}

func (f *Fleet) EndTrip(ctx context.Context, id int64) error {
	_, err := f.runInt(ctx, scriptEnd, []string{drvKey(id)}, id)
	return err
}

// OnlineIDs returns ids of drivers that are not OFFLINE.
func (f *Fleet) OnlineIDs(ctx context.Context) ([]int64, error) {
	ss, err := f.C.SMembers(ctx, "drivers:online").Result()
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(ss))
	for _, s := range ss {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

// AvailableCounts scans cell sets: AVAILABLE drivers per res-8 cell and per vehicle type.
func (f *Fleet) AvailableCounts(ctx context.Context) (byCell map[string]int, byVehicle map[string]int, err error) {
	byCell, byVehicle = map[string]int{}, map[string]int{}
	var keys []string
	iter := f.C.Scan(ctx, 0, "cell:*", 1000).Iterator()
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return nil, nil, err
	}
	pipe := f.C.Pipeline()
	cmds := make([]*redis.IntCmd, len(keys))
	for i, k := range keys {
		cmds[i] = pipe.SCard(ctx, k)
	}
	if len(keys) > 0 {
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, nil, err
		}
	}
	for i, k := range keys {
		parts := strings.SplitN(k, ":", 3) // cell:{vehicle}:{cell8}
		if len(parts) != 3 {
			continue
		}
		n := int(cmds[i].Val())
		byCell[parts[2]] += n
		byVehicle[parts[1]] += n
	}
	return byCell, byVehicle, nil
}

// ---- quotes ------------------------------------------------------------

type Quotes struct{ C *redis.Client }

func (q Quotes) PutQuote(ctx context.Context, sq orders.StoredQuote, ttl time.Duration) error {
	b, err := json.Marshal(sq)
	if err != nil {
		return err
	}
	return q.C.Set(ctx, "quote:"+sq.ID, b, ttl).Err()
}

func (q Quotes) TakeQuote(ctx context.Context, id string) (orders.StoredQuote, error) {
	b, err := q.C.GetDel(ctx, "quote:"+id).Bytes()
	if err == redis.Nil {
		return orders.StoredQuote{}, orders.ErrQuoteExpired
	}
	if err != nil {
		return orders.StoredQuote{}, err
	}
	var sq orders.StoredQuote
	return sq, json.Unmarshal(b, &sq)
}

// ---- surge -------------------------------------------------------------

type Surge struct{ C *redis.Client }

const surgeCells = "surge:cells"

func (s Surge) Multiplier(ctx context.Context, cell7 string) (float64, error) {
	v, err := s.C.HGet(ctx, "surge:"+cell7, "multiplier").Float64()
	if err == redis.Nil {
		return 1.0, nil
	}
	return v, err
}

// Save writes every tracked cell and removes cells no longer tracked
// (each cell update is one surge_set.lua call, pipelined).
func (s Surge) Save(ctx context.Context, cells map[string]pricing.CellState) error {
	old, err := s.C.SMembers(ctx, surgeCells).Result()
	if err != nil {
		return err
	}
	run := func() error {
		pipe := s.C.Pipeline()
		for _, c := range old {
			if _, ok := cells[c]; !ok {
				pipe.EvalSha(ctx, scriptSurge.Hash(), []string{"surge:" + c, surgeCells}, c, "")
			}
		}
		for c, st := range cells {
			pipe.EvalSha(ctx, scriptSurge.Hash(), []string{"surge:" + c, surgeCells}, c,
				strconv.FormatFloat(st.Multiplier, 'f', 2, 64),
				strconv.FormatFloat(st.DemandEWMA, 'f', 3, 64),
				strconv.FormatFloat(st.SupplyEWMA, 'f', 3, 64),
				st.UpdatedAt.UnixMilli(), st.ChangedAt.UnixMilli())
		}
		_, err := pipe.Exec(ctx)
		return err
	}
	err = run()
	if err != nil && strings.Contains(err.Error(), "NOSCRIPT") {
		if err := scriptSurge.Load(ctx, s.C).Err(); err != nil {
			return err
		}
		err = run()
	}
	return err
}

// Load restores the tracker state (pricing-svc restart keeps hysteresis).
func (s Surge) Load(ctx context.Context) (map[string]pricing.CellState, error) {
	cells, err := s.C.SMembers(ctx, surgeCells).Result()
	if err != nil {
		return nil, err
	}
	out := map[string]pricing.CellState{}
	for _, c := range cells {
		m, err := s.C.HGetAll(ctx, "surge:"+c).Result()
		if err != nil || len(m) == 0 {
			continue
		}
		f := func(k string) float64 { v, _ := strconv.ParseFloat(m[k], 64); return v }
		ms := func(k string) time.Time {
			v, _ := strconv.ParseInt(m[k], 10, 64)
			if v <= 0 {
				return time.Time{}
			}
			return time.UnixMilli(v)
		}
		out[c] = pricing.CellState{Multiplier: f("multiplier"), DemandEWMA: f("demand_ewma"), SupplyEWMA: f("supply_ewma"),
			UpdatedAt: ms("updated_at"), ChangedAt: ms("changed_at"), Initialized: true}
	}
	return out, nil
}

// All returns every surging cell (multiplier > 1) for the map.
func (s Surge) All(ctx context.Context) ([]pricing.CellMultiplier, error) {
	cells, err := s.C.SMembers(ctx, surgeCells).Result()
	if err != nil {
		return nil, err
	}
	pipe := s.C.Pipeline()
	cmds := make([]*redis.StringCmd, len(cells))
	for i, c := range cells {
		cmds[i] = pipe.HGet(ctx, "surge:"+c, "multiplier")
	}
	if len(cells) > 0 {
		if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
			return nil, err
		}
	}
	var out []pricing.CellMultiplier
	for i, c := range cmds {
		if m, err := strconv.ParseFloat(c.Val(), 64); err == nil && m > 1 {
			out = append(out, pricing.CellMultiplier{Cell: cells[i], Multiplier: m})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Multiplier > out[j].Multiplier })
	return out, nil
}

// ---- dispatch config -----------------------------------------------------

type DispatchConfig struct {
	Strategy      string `json:"strategy"`
	BatchWindowMs int    `json:"batch_window_ms"`
}

type ConfigStore struct{ C *redis.Client }

const configKey = "config:dispatch"

func (s ConfigStore) Get(ctx context.Context, def DispatchConfig) (DispatchConfig, error) {
	m, err := s.C.HGetAll(ctx, configKey).Result()
	if err != nil {
		return def, err
	}
	out := def
	if v := m["strategy"]; v != "" {
		out.Strategy = v
	}
	if v, err := strconv.Atoi(m["batch_window_ms"]); err == nil && v > 0 {
		out.BatchWindowMs = v
	}
	return out, nil
}

func (s ConfigStore) Set(ctx context.Context, c DispatchConfig) error {
	return s.C.HSet(ctx, configKey, "strategy", c.Strategy, "batch_window_ms", c.BatchWindowMs).Err()
}

// ---- zone leases (Phase 8) -------------------------------------------------

type Leases struct {
	C        *redis.Client
	Instance string
	TTL      time.Duration
}

// AcquireOrRenew returns true if this instance holds the lease on zone.
func (l Leases) AcquireOrRenew(ctx context.Context, zone string) (bool, error) {
	n, err := scriptLease.Run(ctx, l.C, []string{"zone:lease:" + zone}, l.Instance, l.TTL.Milliseconds()).Int64()
	return n == 1, err
}

// ---- pub/sub ---------------------------------------------------------------

func Publish(ctx context.Context, c *redis.Client, channel string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Publish(ctx, channel, b).Err()
}

// Subscribe calls handle for every message until ctx is cancelled.
// go-redis reconnects automatically after a Redis restart.
func Subscribe(ctx context.Context, c *redis.Client, channel string, handle func([]byte)) {
	ps := c.Subscribe(ctx, channel)
	defer ps.Close()
	ch := ps.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case m, ok := <-ch:
			if !ok {
				return
			}
			handle([]byte(m.Payload))
		}
	}
}

// DriverEvent travels on ChanDriverEvents.
type DriverEvent struct {
	Type     string `json:"type"` // offer_response | trip_event
	DriverID int64  `json:"driver_id"`
	OfferID  string `json:"offer_id,omitempty"`
	Accept   bool   `json:"accept,omitempty"`
	TripID   string `json:"trip_id,omitempty"`
	OrderID  string `json:"order_id,omitempty"`
	Event    string `json:"event,omitempty"` // ARRIVING|ARRIVED|PICKED_UP|DELIVERED|CANCELLED
	TS       int64  `json:"ts,omitempty"`
}
