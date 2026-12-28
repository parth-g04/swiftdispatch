// Command pricing-svc recomputes surge multipliers every 10 s per H3 res-7
// cell: demand = orders created in the last 5 min (Postgres), supply =
// AVAILABLE drivers now (Redis cell sets); EWMA α=0.3, clamp [1.0, 2.5],
// hysteresis (≥0.1 change, ≥60 s hold). Results go to Redis surge:{cell7},
// which order-svc reads when quoting.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"swiftdispatch/internal/config"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/h3index"
	"swiftdispatch/internal/httpx"
	"swiftdispatch/internal/metrics"
	"swiftdispatch/internal/orders/pgstore"
	"swiftdispatch/internal/pricing"
	"swiftdispatch/internal/redisx"
)

func main() {
	httpx.SetupLogging("pricing-svc")
	cfg := config.LoadCommon(":8084")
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
	metrics.Register(metrics.SurgeMultiplier)

	store := pgstore.New(pool)
	fl := redisx.NewFleet(rdb)
	surgeStore := redisx.Surge{C: rdb}
	ix := h3index.Select(cfg.Index, geo.NagpurBBox.Center().Lat)
	params := pricing.DefaultSurge
	tracker := pricing.NewTracker(params)
	if cells, err := surgeStore.Load(ctx); err == nil {
		tracker.Cells = cells // keep hysteresis state across restarts
	}
	var mu sync.Mutex

	round := func() {
		now := time.Now()
		demand8, err := store.DemandByCell8(ctx, now.Add(-params.Window))
		if err != nil {
			slog.Warn("demand", "err", err)
			return
		}
		supply8, _, err := fl.AvailableCounts(ctx)
		if err != nil {
			slog.Warn("supply", "err", err)
			return
		}
		demand := map[string]float64{}
		for c, n := range demand8 {
			if c != "" {
				demand[ix.Parent(c, geo.ResSurge)] += float64(n)
			}
		}
		supply := map[string]float64{}
		for c, n := range supply8 {
			supply[ix.Parent(c, geo.ResSurge)] += float64(n)
		}
		mu.Lock()
		tracker.Update(now, demand, supply)
		snapshot := make(map[string]pricing.CellState, len(tracker.Cells))
		for k, v := range tracker.Cells {
			snapshot[k] = v
		}
		top := tracker.Top(20)
		mu.Unlock()
		if err := surgeStore.Save(ctx, snapshot); err != nil {
			slog.Warn("save surge", "err", err)
		}
		metrics.SurgeMultiplier.Reset()
		for _, c := range top {
			metrics.SurgeMultiplier.WithLabelValues(c.Cell).Set(c.Multiplier)
		}
	}
	go func() {
		t := time.NewTicker(config.Duration("SURGE_INTERVAL", params.Interval))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				round()
			}
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/surge", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		top := tracker.Top(1 << 20)
		mu.Unlock()
		httpx.JSON(w, http.StatusOK, map[string]any{"cells": top})
	})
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
