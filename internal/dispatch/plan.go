// Package dispatch matches open orders to available drivers.
//
// Pipeline per tick: SEARCHING orders → grouped by H3 res-6 zone →
// candidate drivers per order (k-ring expansion on res-8 cells) → one ETA
// matrix per zone batch (single OSRM /table call, cached) → strategy
// (greedy_haversine | greedy_eta | hungarian) → offers (driver lock in
// Redis, order SEARCHING→OFFERED in Postgres, push to driver).
package dispatch

import (
	"fmt"
	"math"
	"sort"

	"swiftdispatch/internal/assignment"
	"swiftdispatch/internal/fleet"
	"swiftdispatch/internal/geo"
)

type Strategy string

const (
	GreedyHaversine Strategy = "greedy_haversine"
	GreedyETA       Strategy = "greedy_eta"
	Hungarian       Strategy = "hungarian"
)

var Strategies = []Strategy{GreedyHaversine, GreedyETA, Hungarian}

func ParseStrategy(s string) (Strategy, error) {
	for _, v := range Strategies {
		if string(v) == s {
			return v, nil
		}
	}
	return "", fmt.Errorf("unknown strategy %q (want greedy_haversine|greedy_eta|hungarian)", s)
}

// UsesETA reports whether the strategy needs the OSRM matrix for planning.
func (s Strategy) UsesETA() bool { return s != GreedyHaversine }

// BatchOrder is one order inside a planning batch.
type BatchOrder struct {
	ID         string
	Pickup     geo.Point
	Cell       string
	Candidates []fleet.Driver // already filtered (vehicle, exclusions), nearest first
}

// Pair is a planned (order, driver) match.
type Pair struct {
	OrderID    string
	DriverID   int64
	ETASeconds int
}

// Batch is the planner input: orders in FIFO order plus the union of their
// candidate drivers and (for ETA strategies) the drivers × orders matrix.
type Batch struct {
	Orders  []BatchOrder
	Drivers []fleet.Driver  // union of candidates, sorted by id
	ETA     [][]float64     // ETA[d][o] in seconds (nil for greedy_haversine)
	cand    []map[int64]int // per order: driver id -> driver index (candidate set)
	dIndex  map[int64]int
}

// NewBatch builds the driver union and candidate lookup tables.
func NewBatch(orders []BatchOrder) *Batch {
	b := &Batch{Orders: orders, dIndex: map[int64]int{}}
	for _, o := range orders {
		for _, d := range o.Candidates {
			if _, ok := b.dIndex[d.ID]; !ok {
				b.dIndex[d.ID] = -1
				b.Drivers = append(b.Drivers, d)
			}
		}
	}
	sort.Slice(b.Drivers, func(i, j int) bool { return b.Drivers[i].ID < b.Drivers[j].ID })
	for i, d := range b.Drivers {
		b.dIndex[d.ID] = i
	}
	b.cand = make([]map[int64]int, len(orders))
	for oi, o := range orders {
		b.cand[oi] = map[int64]int{}
		for _, d := range o.Candidates {
			b.cand[oi][d.ID] = b.dIndex[d.ID]
		}
	}
	return b
}

// HaversineETASeconds estimates pickup time from straight-line distance
// (used only by greedy_haversine, which by definition does not ask OSRM).
func HaversineETASeconds(a, b geo.Point, speedMps float64) int {
	return int(math.Round(geo.HaversineMeters(a, b) * 1.3 / speedMps))
}

// PlanGreedyHaversine: orders FIFO; each takes the nearest free candidate by
// straight-line distance.
func PlanGreedyHaversine(b *Batch, speedMps float64) []Pair {
	taken := map[int64]bool{}
	var out []Pair
	for _, o := range b.Orders {
		best, bestD := int64(-1), math.Inf(1)
		var bestPos geo.Point
		for _, d := range o.Candidates {
			if taken[d.ID] {
				continue
			}
			if dist := geo.HaversineMeters(d.Pos, o.Pickup); dist < bestD || dist == bestD && d.ID < best {
				best, bestD, bestPos = d.ID, dist, d.Pos
			}
		}
		if best >= 0 {
			taken[best] = true
			out = append(out, Pair{OrderID: o.ID, DriverID: best, ETASeconds: HaversineETASeconds(bestPos, o.Pickup, speedMps)})
		}
	}
	return out
}

// PlanGreedyETA: orders FIFO; each takes the free candidate with the lowest
// road ETA, ignoring pairs above maxETASeconds.
func PlanGreedyETA(b *Batch, maxETASeconds float64) []Pair {
	taken := map[int]bool{}
	var out []Pair
	for oi, o := range b.Orders {
		best, bestETA := -1, math.Inf(1)
		for _, d := range o.Candidates {
			di := b.cand[oi][d.ID]
			if taken[di] {
				continue
			}
			eta := b.ETA[di][oi]
			if eta > maxETASeconds || math.IsInf(eta, 1) || math.IsNaN(eta) {
				continue
			}
			if eta < bestETA || eta == bestETA && b.Drivers[di].ID < b.Drivers[best].ID {
				best, bestETA = di, eta
			}
		}
		if best >= 0 {
			taken[best] = true
			out = append(out, Pair{OrderID: o.ID, DriverID: b.Drivers[best].ID, ETASeconds: int(math.Round(bestETA))})
		}
	}
	return out
}

// PlanHungarian builds C[d][o] = ETA (BigM if the driver is not a candidate,
// the route is impossible or the ETA exceeds maxETASeconds), solves the
// assignment optimally and drops any pair that landed on a BigM cell.
func PlanHungarian(b *Batch, maxETASeconds float64) []Pair {
	nd, no := len(b.Drivers), len(b.Orders)
	if nd == 0 || no == 0 {
		return nil
	}
	cost := make([][]int64, nd)
	for di := range cost {
		cost[di] = make([]int64, no)
		for oi := range cost[di] {
			cost[di][oi] = assignment.BigM
		}
	}
	for oi := range b.Orders {
		for _, di := range b.cand[oi] {
			eta := b.ETA[di][oi]
			if eta <= maxETASeconds && !math.IsInf(eta, 1) && !math.IsNaN(eta) {
				cost[di][oi] = int64(math.Round(eta))
			}
		}
	}
	assign := assignment.Solve(cost)
	byOrder := make([]int, no)
	for i := range byOrder {
		byOrder[i] = -1
	}
	for di, oi := range assign {
		if oi >= 0 && cost[di][oi] < assignment.BigM {
			byOrder[oi] = di
		}
	}
	var out []Pair
	for oi, di := range byOrder { // emit in FIFO order of orders
		if di >= 0 {
			out = append(out, Pair{OrderID: b.Orders[oi].ID, DriverID: b.Drivers[di].ID, ETASeconds: int(cost[di][oi])})
		}
	}
	return out
}
