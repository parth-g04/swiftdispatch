package sim

import (
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
)

// KPI is the per-run summary written to the KPI CSV.
type KPI struct {
	Scenario      string
	Strategy      string
	Seed          int64
	Drivers       int
	Indexer       string
	Router        string
	BatchWindowMs int64
	Surge         bool

	Quotes              int
	QuotesAbandoned     int
	OrdersCreated       int
	EvalOrders          int // created early enough to be judged
	Assigned            int
	AssignedWithin60s   int
	Expired             int
	CancelledByCustomer int
	Delivered           int
	OffersSent          int
	OffersDeclined      int
	OffersTimedOut      int
	LateAccepts         int

	MatchRate         float64 // assigned within 60 s / created
	FillRate          float64 // assigned at all / created
	AvgWaitToAssignS  float64
	PickupETAAvgS     float64 // realized: accept -> arrival at pickup
	PickupETAP50S     float64
	PickupETAP90S     float64
	PlannedETAAvgS    float64 // what dispatch predicted
	DriverUtilization float64 // on-trip time / online time
	AvgSurge          float64
	MaxSurge          float64
	Batches           int
	AvgBatchOrders    float64
	SolverMsAvg       float64
	SolverMsMax       float64

	pickupETAs  []float64
	plannedETAs []float64
	onTripSecs  float64
	onlineSecs  float64
	waitSum     float64
	surgeSum    float64
	batchOrders int
	solverMsSum float64
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

// Percentile uses the nearest-rank method on a copy of xs.
func Percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	c := append([]float64(nil), xs...)
	sort.Float64s(c)
	rank := int(math.Ceil(p/100*float64(len(c)))) - 1
	return c[max(0, min(rank, len(c)-1))]
}

func (k *KPI) finish() {
	if k.EvalOrders > 0 {
		k.MatchRate = float64(k.AssignedWithin60s) / float64(k.EvalOrders)
		k.FillRate = float64(k.Assigned) / float64(k.EvalOrders)
	}
	if k.Assigned > 0 {
		k.AvgWaitToAssignS = k.waitSum / float64(k.Assigned)
	}
	k.PickupETAAvgS = mean(k.pickupETAs)
	k.PickupETAP50S = Percentile(k.pickupETAs, 50)
	k.PickupETAP90S = Percentile(k.pickupETAs, 90)
	k.PlannedETAAvgS = mean(k.plannedETAs)
	if k.onlineSecs > 0 {
		k.DriverUtilization = k.onTripSecs / k.onlineSecs
	}
	if k.OrdersCreated > 0 {
		k.AvgSurge = k.surgeSum / float64(k.OrdersCreated)
	}
	if k.MaxSurge == 0 {
		k.MaxSurge = 1
	}
	if k.Batches > 0 {
		k.AvgBatchOrders = float64(k.batchOrders) / float64(k.Batches)
		k.SolverMsAvg = k.solverMsSum / float64(k.Batches)
	}
}

var kpiHeader = []string{
	"scenario", "strategy", "seed", "drivers", "indexer", "router", "batch_window_ms", "surge",
	"quotes", "quotes_abandoned", "orders_created", "orders_evaluated", "assigned", "assigned_within_60s",
	"match_rate", "fill_rate", "avg_wait_to_assign_s", "pickup_eta_avg_s", "pickup_eta_p50_s", "pickup_eta_p90_s",
	"planned_eta_avg_s", "driver_utilization", "expired", "cancelled_by_customer", "delivered",
	"offers_sent", "offers_declined", "offers_timed_out", "avg_surge", "max_surge",
	"batches", "avg_batch_orders", "solver_ms_avg", "solver_ms_max",
}

func f2(x float64) string { return strconv.FormatFloat(x, 'f', 2, 64) }
func f4(x float64) string { return strconv.FormatFloat(x, 'f', 4, 64) }

func (k *KPI) row() []string {
	return []string{
		k.Scenario, k.Strategy, strconv.FormatInt(k.Seed, 10), strconv.Itoa(k.Drivers), k.Indexer, k.Router,
		strconv.FormatInt(k.BatchWindowMs, 10), strconv.FormatBool(k.Surge),
		strconv.Itoa(k.Quotes), strconv.Itoa(k.QuotesAbandoned), strconv.Itoa(k.OrdersCreated), strconv.Itoa(k.EvalOrders),
		strconv.Itoa(k.Assigned), strconv.Itoa(k.AssignedWithin60s),
		f4(k.MatchRate), f4(k.FillRate), f2(k.AvgWaitToAssignS), f2(k.PickupETAAvgS), f2(k.PickupETAP50S), f2(k.PickupETAP90S),
		f2(k.PlannedETAAvgS), f4(k.DriverUtilization), strconv.Itoa(k.Expired), strconv.Itoa(k.CancelledByCustomer), strconv.Itoa(k.Delivered),
		strconv.Itoa(k.OffersSent), strconv.Itoa(k.OffersDeclined), strconv.Itoa(k.OffersTimedOut), f2(k.AvgSurge), f2(k.MaxSurge),
		strconv.Itoa(k.Batches), f2(k.AvgBatchOrders), f4(k.SolverMsAvg), f4(k.SolverMsMax),
	}
}

// AppendCSV appends the KPI row to path, writing the header if new.
func (k *KPI) AppendCSV(path string) error {
	_, statErr := os.Stat(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	if os.IsNotExist(statErr) {
		w.Write(kpiHeader)
	}
	w.Write(k.row())
	w.Flush()
	return w.Error()
}

// TSRow is one minute of the per-run time series.
type TSRow struct {
	Minute      int
	Created     int
	Assigned    int
	Open        int
	Available   int
	Offered     int
	OnTrip      int
	MaxSurge    float64
	SurgedCells int
	// AvgQuotedSurge is the mean multiplier customers were quoted this minute.
	AvgQuotedSurge float64
}

func WriteTimeSeries(path string, rows []TSRow) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write([]string{"minute", "orders_created_cum", "assigned_cum", "open_orders", "available_drivers", "offered_drivers", "on_trip_drivers", "max_surge", "surged_cells", "avg_quoted_surge"})
	for _, r := range rows {
		w.Write([]string{strconv.Itoa(r.Minute), strconv.Itoa(r.Created), strconv.Itoa(r.Assigned), strconv.Itoa(r.Open),
			strconv.Itoa(r.Available), strconv.Itoa(r.Offered), strconv.Itoa(r.OnTrip), f2(r.MaxSurge), strconv.Itoa(r.SurgedCells), f2(r.AvgQuotedSurge)})
	}
	w.Flush()
	return w.Error()
}

// MarkdownTable renders KPIs as the README/RESULTS comparison table.
func MarkdownTable(w io.Writer, ks []*KPI) {
	label := map[string]string{
		"greedy_haversine": "Greedy nearest (straight line)",
		"greedy_eta":       "Greedy nearest (road ETA)",
		"hungarian":        "Batched Hungarian",
	}
	fmt.Fprintln(w, "| Scenario | Strategy | Orders | Match rate (≤60 s) | Fill rate | Avg pickup ETA | p90 pickup ETA | Driver utilization | Expired+cancelled | Avg solver ms |")
	fmt.Fprintln(w, "|---|---|---|---|---|---|---|---|---|---|")
	for _, k := range ks {
		name := label[k.Strategy]
		if k.Strategy == "hungarian" {
			name = fmt.Sprintf("Batched Hungarian (%g s window)", float64(k.BatchWindowMs)/1000)
		}
		fmt.Fprintf(w, "| %s | %s | %d | %.1f%% | %.1f%% | %.0f s | %.0f s | %.1f%% | %d | %.3f |\n",
			k.Scenario, name, k.EvalOrders, 100*k.MatchRate, 100*k.FillRate, k.PickupETAAvgS, k.PickupETAP90S,
			100*k.DriverUtilization, k.Expired+k.CancelledByCustomer, k.SolverMsAvg)
	}
}

// BusinessFingerprint is used by the determinism test (excludes timings).
func (k *KPI) BusinessFingerprint() string {
	r := k.row()
	return strings.Join(r[:len(r)-2], ",")
}
