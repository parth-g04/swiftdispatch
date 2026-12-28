// Command history-writer consumes raw pings from Kafka (driver-locations)
// and COPYs them into the daily-partitioned location_history table.
// Offsets are committed only after a successful insert (at-least-once).
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"time"

	"swiftdispatch/internal/config"
	"swiftdispatch/internal/history"
	"swiftdispatch/internal/httpx"
	"swiftdispatch/internal/kafkax"
	"swiftdispatch/internal/metrics"
	"swiftdispatch/internal/orders/pgstore"
	"swiftdispatch/internal/redisx"
)

func main() {
	httpx.SetupLogging("history-writer")
	cfg := config.LoadCommon(":8086")
	ctx, stop := httpx.SignalContext()
	defer stop()

	pool, err := pgstore.Connect(ctx, cfg.PostgresDSN)
	if err != nil {
		fatal(err)
	}
	defer pool.Close()
	w := history.NewWriter(pool)
	now := time.Now()
	for _, d := range []time.Time{now, now.Add(24 * time.Hour)} {
		if err := w.EnsurePartition(ctx, d); err != nil {
			fatal(err)
		}
	}
	cons, err := kafkax.NewConsumer(cfg.KafkaBrokers, config.String("KAFKA_GROUP", "history-writer"), kafkax.TopicDriverLocations)
	if err != nil {
		fatal(err)
	}
	defer cons.Close()
	metrics.Register(metrics.HistoryRowsWritten)

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.Handler())
	httpx.Health(mux, func(c context.Context) error { return pool.Ping(c) })
	go func() {
		if err := httpx.Serve(ctx, cfg.HTTPAddr, mux); err != nil {
			slog.Error("http", "err", err)
		}
	}()

	maxBatch := config.Int("HISTORY_BATCH", 5000)
	for ctx.Err() == nil {
		recs, err := cons.Poll(ctx, maxBatch)
		if err != nil {
			slog.Error("poll", "err", err)
			return
		}
		if len(recs) == 0 {
			continue
		}
		rows := make([]history.Row, 0, len(recs))
		for _, r := range recs {
			var p redisx.Ping
			if json.Unmarshal(r.Value, &p) != nil || p.DriverID == 0 {
				continue
			}
			rows = append(rows, history.Row{DriverID: p.DriverID, TS: time.UnixMilli(p.TS), Lat: p.Lat, Lng: p.Lng, SpeedMps: float32(p.SpeedMps)})
		}
		for attempt := 0; ; attempt++ {
			n, err := w.Insert(ctx, rows)
			if err == nil {
				metrics.HistoryRowsWritten.Add(float64(n))
				break
			}
			slog.Warn("insert failed, retrying", "err", err, "attempt", attempt)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(min(attempt+1, 10)) * time.Second):
			}
		}
		if err := cons.Commit(ctx); err != nil {
			slog.Warn("commit", "err", err)
		}
	}
}

func fatal(err error) {
	slog.Error("fatal", "err", err)
	os.Exit(1)
}
