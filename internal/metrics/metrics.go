// Package metrics defines every Prometheus metric from ARCHITECTURE.md §6
// in one place. Services register what they use with Register.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	PingsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sd_pings_total", Help: "Driver location pings received.",
	})
	PingsCoalesced = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sd_pings_coalesced_total", Help: "Pings replaced by a newer ping of the same driver before processing (backpressure).",
	})
	PingsDropped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sd_pings_dropped_total", Help: "Pings not forwarded, by reason.",
	}, []string{"reason"})
	PingIngestSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "sd_ping_ingest_seconds", Help: "Time from ping receipt to Redis update.",
		Buckets: prometheus.ExponentialBuckets(0.0005, 2, 14),
	})
	AvailableDrivers = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "sd_available_drivers", Help: "AVAILABLE drivers by vehicle type.",
	}, []string{"vehicle"})
	OpenOrders = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sd_open_orders", Help: "Orders in SEARCHING or OFFERED.",
	})
	BatchSize = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "sd_batch_size", Help: "Orders per dispatch batch.",
		Buckets: []float64{1, 2, 3, 5, 8, 13, 21, 34, 55, 89, 144},
	})
	AssignmentSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "sd_assignment_seconds", Help: "Solver time per batch.",
		Buckets: prometheus.ExponentialBuckets(0.00001, 2.5, 14),
	}, []string{"strategy"})
	OSRMSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "sd_osrm_seconds", Help: "OSRM request latency.",
		Buckets: prometheus.ExponentialBuckets(0.001, 2, 13),
	}, []string{"op"})
	OffersTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sd_offers_total", Help: "Offers by outcome.",
	}, []string{"outcome"})
	MatchRate = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sd_match_rate", Help: "Share of orders (last 15 min) assigned within 60 s.",
	})
	PickupETASeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "sd_pickup_eta_seconds", Help: "Planned pickup ETA of accepted offers.",
		Buckets: []float64{30, 60, 120, 180, 240, 300, 420, 600, 900},
	})
	SurgeMultiplier = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "sd_surge_multiplier", Help: "Surge multiplier of the top surging res-7 cells.",
	}, []string{"cell"})
	OrdersTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sd_orders_total", Help: "Order lifecycle events.",
	}, []string{"event"})
	HistoryRowsWritten = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sd_history_rows_written_total", Help: "location_history rows inserted.",
	})
	ZonesOwned = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sd_zones_owned", Help: "Dispatch zones leased by this instance.",
	})
	WSConnections = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sd_ws_connections", Help: "Open WebSocket connections.",
	})
)

// Register registers collectors, ignoring duplicates.
func Register(cs ...prometheus.Collector) {
	for _, c := range cs {
		if err := prometheus.Register(c); err != nil {
			if _, ok := err.(prometheus.AlreadyRegisteredError); !ok {
				panic(err)
			}
		}
	}
}

// Handler serves /metrics.
func Handler() http.Handler { return promhttp.Handler() }
