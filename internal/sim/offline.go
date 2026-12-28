package sim

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"sort"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/dispatch"
	"swiftdispatch/internal/fleet"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/ids"
	"swiftdispatch/internal/orders"
	"swiftdispatch/internal/osrm"
	"swiftdispatch/internal/pricing"
)

// Offline runs a whole scenario in-process with a manual clock that advances
// one simulated second per step, as fast as the CPU allows. It uses the real
// dispatch engine, order store semantics, fleet locking semantics and surge
// pricing, so the KPIs reflect the production algorithms. With the same
// seed, scenario and strategy the business KPIs are identical run to run.
type Offline struct {
	Scenario    *Scenario
	Strategy    dispatch.Strategy
	Router      osrm.Router
	RouterName  string
	Indexer     geo.Indexer
	Seed        int64
	BatchWindow time.Duration
	Surge       bool // dynamic surge (Phase 6); false = fixed 1.0
	Progress    io.Writer
}

type pendingResponse struct {
	dueAt    int
	offerID  string
	driverID int64
	eta      int
	silent   bool // driver never answers -> timeout
}

type tracker struct {
	created      time.Time
	patienceAt   int
	surge        float64
	evaluated    bool
	assigned     bool
	assignedWait float64
}

func (r *Offline) Run(ctx context.Context) (*KPI, []TSRow, error) {
	sc := r.Scenario
	demandRng := rand.New(rand.NewSource(r.Seed))
	driverRng := rand.New(rand.NewSource(r.Seed + 1))
	decideRng := rand.New(rand.NewSource(r.Seed + 2))
	start := sc.Start()
	clk := clock.NewManual(start)
	box := sc.BBox()
	ix := r.Indexer

	fl := fleet.NewMem(clk)
	store := orders.NewMemStore()
	surge := pricing.NewTracker(pricing.DefaultSurge)
	var surgeSrc orders.SurgeSource = orders.FixedSurge(1)
	if r.Surge {
		surgeSrc = trackerSource{surge}
	}
	svc := &orders.Service{
		Store: store, Quotes: orders.NewMemQuotes(), Surge: surgeSrc, Router: r.Router, Indexer: ix,
		Clock: clk, IDs: ids.NewSeeded(r.Seed + 3), QuoteTTL: 2 * time.Minute, OrderTTL: 120 * time.Second,
	}
	cfg := dispatch.DefaultConfig()
	cfg.Strategy = r.Strategy
	if r.BatchWindow > 0 {
		cfg.BatchWindow = r.BatchWindow
	}

	kpi := &KPI{Scenario: sc.Name, Strategy: string(r.Strategy), Seed: r.Seed, Drivers: sc.Drivers.Count,
		Indexer: ix.Name(), Router: r.RouterName, BatchWindowMs: cfg.BatchWindow.Milliseconds(), Surge: r.Surge}
	var inbox []pendingResponse
	sec := 0
	drivers := make([]*Driver, sc.Drivers.Count)
	byID := map[int64]*Driver{}

	eng := &dispatch.Engine{
		Store: store, Drivers: fl, Locker: fl, ETA: osrm.NewETACache(r.Router, clk, 30*time.Second),
		Indexer: ix, Clock: clk, IDs: ids.NewSeeded(r.Seed + 4), Config: func() dispatch.Config { return cfg },
	}
	eng.Notifier = notifierFunc(func(m dispatch.OfferMessage) {
		d := byID[m.DriverID]
		d.Phase = PhaseOffered
		delay := sc.Drivers.ResponseDelayMin + decideRng.Float64()*(sc.Drivers.ResponseDelayMax-sc.Drivers.ResponseDelayMin)
		inbox = append(inbox, pendingResponse{
			dueAt: sec + int(delay+0.5), offerID: m.OfferID, driverID: m.DriverID, eta: m.ETASeconds,
			silent: decideRng.Float64() < sc.Drivers.NoResponseProb,
		})
		kpi.OffersSent++
	})
	eng.OnBatch = func(b dispatch.BatchStats) {
		if b.Drivers == 0 {
			return
		}
		kpi.Batches++
		kpi.batchOrders += b.Orders
		ms := float64(b.SolverTime.Microseconds()) / 1000
		kpi.solverMsSum += ms
		if ms > kpi.SolverMsMax {
			kpi.SolverMsMax = ms
		}
	}

	// --- drivers -----------------------------------------------------------
	vk, vw := cumulative(sc.Drivers.VehicleMix)
	for i := range drivers {
		p := box.Random(driverRng)
		if driverRng.Float64() < sc.Drivers.HotspotBias {
			if hp, ok := sc.HotspotPoint(driverRng); ok {
				p = hp
			}
		}
		if snapped, err := r.Router.Nearest(ctx, p); err == nil {
			p = snapped
		}
		d := &Driver{ID: int64(i + 1), VehicleType: pick(driverRng, vk, vw), Pos: p,
			NextPingAt: driverRng.Float64() * sc.Drivers.PingIntervalS}
		if driverRng.Float64() < sc.Drivers.ParkProb {
			d.parkedUntil = driverRng.Float64() * 300
		}
		drivers[i] = d
		byID[d.ID] = d
		fl.Move(d.ID, d.Pos, ix.Cell(d.Pos, geo.ResDriver), d.VehicleType, fleet.Available)
	}

	// --- bookkeeping ---------------------------------------------------------
	demand := NewDemand(sc, demandRng)
	track := map[string]*tracker{}
	var waiting []string // unassigned orders in creation order
	type demandEvent struct {
		sec  int
		cell string
	}
	var demandQ []demandEvent
	demandCount := map[string]float64{}
	durationS := int(sc.DurationMinutes * 60)
	evalCutoff := durationS - 120 // orders created later cannot be fully judged
	warmupS := int(sc.WarmupMinutes * 60)
	var ts []TSRow
	var surgeTop []pricing.CellMultiplier
	minuteSurgeSum, minuteQuotes := 0.0, 0

	for sec = 0; sec < durationS; sec++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		now := start.Add(time.Duration(sec) * time.Second)
		clk.Set(now)
		min := float64(sec) / 60
		speedF, _ := sc.Factors(min)

		// (a) new demand
		for _, req := range demand.Step(min, 1) {
			q, err := svc.Quote(ctx, orders.QuoteRequest{Pickup: req.Pickup, Dropoff: req.Dropoff, VehicleType: req.VehicleType})
			if err != nil {
				return nil, nil, fmt.Errorf("quote: %w", err)
			}
			kpi.Quotes++
			minuteSurgeSum += q.SurgeMultiplier
			minuteQuotes++
			if req.U < pricing.AbandonProbability(q.SurgeMultiplier) {
				kpi.QuotesAbandoned++
				continue
			}
			o, err := svc.PlaceOrder(ctx, q.ID, 1)
			if err != nil {
				return nil, nil, fmt.Errorf("order: %w", err)
			}
			kpi.OrdersCreated++
			kpi.surgeSum += q.SurgeMultiplier
			if q.SurgeMultiplier > kpi.MaxSurge {
				kpi.MaxSurge = q.SurgeMultiplier
			}
			track[o.ID] = &tracker{created: now, patienceAt: sec + int(req.PatienceS), surge: q.SurgeMultiplier, evaluated: sec >= warmupS && sec < evalCutoff}
			if sec >= warmupS && sec < evalCutoff {
				kpi.EvalOrders++
			}
			waiting = append(waiting, o.ID)
			demandQ = append(demandQ, demandEvent{sec, q.SurgeCell})
			demandCount[q.SurgeCell]++
		}

		// (b) impatient customers cancel while still unassigned
		kept := waiting[:0]
		for _, id := range waiting {
			t := track[id]
			if t.assigned {
				continue
			}
			o, _ := store.GetOrder(ctx, id)
			if o.Status != orders.OrderSearching && o.Status != orders.OrderOffered {
				continue // expired or cancelled
			}
			if sec >= t.patienceAt {
				if _, _, closed, err := store.CancelOrder(ctx, id, now); err == nil {
					kpi.CancelledByCustomer++
					if closed != nil {
						fl.Release(ctx, closed.DriverID, id)
					}
				}
				continue
			}
			kept = append(kept, id)
		}
		waiting = kept

		// (c) driver responses that are due
		sort.SliceStable(inbox, func(i, j int) bool {
			if inbox[i].dueAt != inbox[j].dueAt {
				return inbox[i].dueAt < inbox[j].dueAt
			}
			return inbox[i].offerID < inbox[j].offerID
		})
		n := 0
		for n < len(inbox) && inbox[n].dueAt <= sec {
			resp := inbox[n]
			n++
			if resp.silent {
				continue
			}
			d := byID[resp.driverID]
			accept := decideRng.Float64() < AcceptProbability(sc.Drivers.AcceptanceBase, sc.Drivers.AcceptanceETAS, resp.eta)
			trip, err := eng.HandleResponse(ctx, resp.offerID, accept)
			if !accept {
				kpi.OffersDeclined++
				d.Phase = PhaseIdle
				continue
			}
			if err != nil || trip == nil {
				kpi.LateAccepts++
				d.Phase = PhaseIdle
				continue
			}
			o, _ := store.GetOrder(ctx, trip.OrderID)
			t := track[o.ID]
			t.assigned = true
			wait := now.Sub(t.created).Seconds()
			if t.evaluated {
				kpi.Assigned++
				if wait <= 60 {
					kpi.AssignedWithin60s++
				}
				kpi.waitSum += wait
			}
			d.Phase = PhaseToPickup
			d.OrderID, d.TripID, d.Pickup, d.Dropoff = o.ID, trip.ID, o.Pickup, o.Dropoff
			d.AcceptedAt = float64(sec)
			d.PlannedETA = trip.PickupETASeconds
			rt, ok := RouteOrStraight(ctx, r.Router, d.Pos, o.Pickup)
			if !ok {
				d.RouteErrors++
			}
			d.SetRoute(rt)
			store.AdvanceTrip(ctx, trip.ID, orders.TripArriving, now)
		}
		inbox = inbox[n:]

		// (d) offer timeouts and order expiry
		to, err := eng.SweepTimeouts(ctx)
		if err != nil {
			return nil, nil, err
		}
		kpi.OffersTimedOut += to
		exp, _ := store.ExpireOrders(ctx, now)
		for _, o := range exp {
			if track[o.ID].evaluated {
				kpi.Expired++
			}
		}

		// (e) dispatch
		if _, err := eng.Tick(ctx); err != nil {
			return nil, nil, err
		}

		// (f) movement
		for _, d := range drivers {
			measuring := sec >= warmupS
			if measuring {
				d.OnlineSecs++
			}
			switch d.Phase {
			case PhaseToPickup, PhaseAtPickup, PhaseToDropoff:
				if measuring {
					d.OnTripSecs++
				}
			case PhaseOffered:
				if st, _ := fl.Get(d.ID); st.Status == fleet.Available {
					d.Phase = PhaseIdle // silent offer timed out / order cancelled
				}
			}
			switch d.Phase {
			case PhaseIdle, PhaseOffered:
				if !d.HasRoute() && float64(sec) >= d.parkedUntil && d.Phase == PhaseIdle {
					if driverRng.Float64() < sc.Drivers.ParkProb {
						d.parkedUntil = float64(sec) + 60 + driverRng.Float64()*240
					} else {
						target := sc.WanderTarget(driverRng, d.Pos)
						if len(surgeTop) > 0 && driverRng.Float64() < sc.Drivers.SurgeChaseProb {
							for _, c := range surgeTop {
								if cp := ix.Center(c.Cell); geo.HaversineMeters(cp, d.Pos) < 2*sc.Drivers.WanderRadiusM {
									target = box.Clamp(geo.Offset(cp, driverRng.NormFloat64()*300, driverRng.NormFloat64()*300))
									break
								}
							}
						}
						rt, _ := RouteOrStraight(ctx, r.Router, d.Pos, target)
						d.SetRoute(rt)
					}
				}
				d.Advance(1, speedF)
			case PhaseToPickup:
				if d.Advance(1, speedF) || !d.HasRoute() {
					d.Phase = PhaseAtPickup
					d.ArrivedAt = float64(sec)
					d.parkedUntil = float64(sec) + sc.Drivers.PickupDwellS
					store.AdvanceTrip(ctx, d.TripID, orders.TripArrived, now)
					if track[d.OrderID].evaluated {
						kpi.pickupETAs = append(kpi.pickupETAs, d.ArrivedAt-d.AcceptedAt)
						kpi.plannedETAs = append(kpi.plannedETAs, float64(d.PlannedETA))
					}
				}
			case PhaseAtPickup:
				if float64(sec) >= d.parkedUntil {
					store.AdvanceTrip(ctx, d.TripID, orders.TripPickedUp, now)
					rt, ok := RouteOrStraight(ctx, r.Router, d.Pos, d.Dropoff)
					if !ok {
						d.RouteErrors++
					}
					d.SetRoute(rt)
					d.Phase = PhaseToDropoff
				}
			case PhaseToDropoff:
				if d.Advance(1, speedF) || !d.HasRoute() {
					store.AdvanceTrip(ctx, d.TripID, orders.TripDelivered, now)
					fl.EndTrip(ctx, d.ID)
					kpi.Delivered++
					d.Phase = PhaseIdle
					d.OrderID, d.TripID = "", ""
				}
			}
			if float64(sec) >= d.NextPingAt {
				fl.Move(d.ID, d.Pos, ix.Cell(d.Pos, geo.ResDriver), "", "")
				d.NextPingAt += sc.Drivers.PingIntervalS
			}
		}

		// (g) surge every 10 s: demand = orders in the last 5 min per res-7 cell,
		// supply = AVAILABLE drivers now per res-7 cell.
		if r.Surge && sec%10 == 0 {
			for len(demandQ) > 0 && demandQ[0].sec <= sec-300 {
				demandCount[demandQ[0].cell]--
				if demandCount[demandQ[0].cell] <= 0 {
					delete(demandCount, demandQ[0].cell)
				}
				demandQ = demandQ[1:]
			}
			supply := map[string]float64{}
			for cell, c := range fl.AvailableByCell() {
				supply[ix.Parent(cell, geo.ResSurge)] += float64(c)
			}
			surge.Update(now, demandCount, supply)
			surgeTop = surge.Top(20)
		}

		// (h) time series every minute
		if sec%60 == 59 {
			open, _ := store.ListSearching(ctx, 0)
			row := TSRow{Minute: (sec + 1) / 60, Created: kpi.OrdersCreated, Assigned: kpi.Assigned, Open: len(open)}
			for _, d := range fl.Snapshot() {
				switch d.Status {
				case fleet.Available:
					row.Available++
				case fleet.OnTrip:
					row.OnTrip++
				case fleet.Offered:
					row.Offered++
				}
			}
			top := surge.Top(1)
			if len(top) > 0 {
				row.MaxSurge = top[0].Multiplier
			} else {
				row.MaxSurge = 1
			}
			row.SurgedCells = len(surge.Top(1 << 30))
			row.AvgQuotedSurge = 1
			if minuteQuotes > 0 {
				row.AvgQuotedSurge = minuteSurgeSum / float64(minuteQuotes)
			}
			minuteSurgeSum, minuteQuotes = 0, 0
			ts = append(ts, row)
			if r.Progress != nil && row.Minute%10 == 0 {
				fmt.Fprintf(r.Progress, "  [%s/%s] minute %d: created=%d assigned=%d open=%d avail=%d on_trip=%d avg_quoted_surge=%.2f\n",
					sc.Name, r.Strategy, row.Minute, row.Created, row.Assigned, row.Open, row.Available, row.OnTrip, row.AvgQuotedSurge)
			}
		}
	}
	for _, d := range drivers {
		kpi.onTripSecs += d.OnTripSecs
		kpi.onlineSecs += d.OnlineSecs
	}
	kpi.finish()
	return kpi, ts, nil
}

type notifierFunc func(dispatch.OfferMessage)

func (f notifierFunc) SendOffer(_ context.Context, m dispatch.OfferMessage) error {
	f(m)
	return nil
}

type trackerSource struct{ t *pricing.Tracker }

func (s trackerSource) Multiplier(_ context.Context, cell string) (float64, error) {
	return s.t.Multiplier(cell), nil
}
