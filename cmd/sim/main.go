// Command sim is the SwiftDispatch city simulator.
//
//	offline: run a scenario in-process (real dispatch/orders/pricing code,
//	         manual clock, deterministic) and write KPI CSVs. Used for
//	         experiments: make sim SCENARIO=rush_hour STRATEGY=hungarian
//	live:    drive the running services over HTTP/WebSocket with N moving
//	         drivers and Poisson orders (the demo with the live map)
//	stub:    Phase 1 stub ping receiver that prints ingest rates
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"swiftdispatch/internal/dispatch"
	"swiftdispatch/internal/geo"

	"swiftdispatch/internal/osrm"
	"swiftdispatch/internal/sim"
)

func main() {
	var (
		mode       = flag.String("mode", "offline", "offline | live | stub")
		scenario   = flag.String("scenario", "scenarios/normal_day.yaml", "scenario file")
		strategy   = flag.String("strategy", "hungarian", "greedy_haversine | greedy_eta | hungarian | all")
		seed       = flag.Int64("seed", 0, "random seed (0 = scenario seed)")
		drivers    = flag.Int("drivers", 0, "override driver count")
		duration   = flag.Float64("duration", 0, "override duration in minutes")
		osrmURL    = flag.String("osrm", os.Getenv("OSRM_URL"), "OSRM base URL; empty = synthetic router")
		index      = flag.String("index", "h3", "spatial index: h3 | hexgrid")
		surge      = flag.Bool("surge", true, "dynamic surge pricing (Phase 6)")
		batchMs    = flag.Int("batch-window-ms", 2000, "Hungarian batch window")
		outDir     = flag.String("out", "out", "output directory for KPI CSVs")
		api        = flag.String("api", "http://localhost:8080", "live mode: API gateway base URL")
		speedup    = flag.Float64("speedup", 1, "live mode: simulated seconds per wall second")
		listen     = flag.String("listen", ":7070", "stub mode: listen address")
		sendOrders = flag.Bool("orders", true, "live mode: generate orders")
	)
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if *mode == "stub" {
		runStub(ctx, *listen)
		return
	}

	sc, err := sim.LoadScenario(*scenario)
	if err != nil {
		log.Fatal(err)
	}
	if *seed != 0 {
		sc.Seed = *seed
	}
	if *drivers > 0 {
		sc.Drivers.Count = *drivers
	}
	if *duration > 0 {
		sc.DurationMinutes = *duration
	}

	var ix geo.Indexer
	switch *index {
	case "h3":
		ix = h3Indexer()
	case "hexgrid":
		ix = geo.NewHexGrid(sc.BBox().Center().Lat)
	default:
		log.Fatalf("unknown index %q", *index)
	}
	var router osrm.Router
	routerName := "synthetic"
	if *osrmURL != "" {
		c := osrm.NewClient(*osrmURL)
		if _, err := c.Nearest(ctx, sc.BBox().Center()); err != nil {
			log.Fatalf("OSRM at %s is not reachable (%v). Start it with `make up` or omit -osrm to use the synthetic router.", *osrmURL, err)
		}
		router, routerName = c, "osrm"
	} else {
		router = osrm.NewSynthetic(sc.BBox())
	}

	if *mode == "live" {
		if err := runLive(ctx, liveConfig{Scenario: sc, API: strings.TrimRight(*api, "/"), Speedup: *speedup, Router: router, Indexer: ix, Orders: *sendOrders}); err != nil {
			log.Fatal(err)
		}
		return
	}

	strategies := []dispatch.Strategy{}
	if *strategy == "all" {
		strategies = dispatch.Strategies
	} else {
		s, err := dispatch.ParseStrategy(*strategy)
		if err != nil {
			log.Fatal(err)
		}
		strategies = append(strategies, s)
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		log.Fatal(err)
	}
	var results []*sim.KPI
	for _, s := range strategies {
		start := time.Now()
		fmt.Printf("running %s / %s (seed %d, %d drivers, %s router, %s index, surge=%v)\n",
			sc.Name, s, sc.Seed, sc.Drivers.Count, routerName, ix.Name(), *surge)
		run := &sim.Offline{Scenario: sc, Strategy: s, Router: router, RouterName: routerName, Indexer: ix,
			Seed: sc.Seed, BatchWindow: time.Duration(*batchMs) * time.Millisecond, Surge: *surge, Progress: os.Stdout}
		k, ts, err := run.Run(ctx)
		if err != nil {
			log.Fatal(err)
		}
		if err := k.AppendCSV(filepath.Join(*outDir, "kpi_summary.csv")); err != nil {
			log.Fatal(err)
		}
		tsPath := filepath.Join(*outDir, fmt.Sprintf("ts_%s_%s_seed%d.csv", sc.Name, s, sc.Seed))
		if err := sim.WriteTimeSeries(tsPath, ts); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("  done in %s: match rate %.1f%%, avg pickup %.0f s, p90 %.0f s, utilization %.1f%%\n",
			time.Since(start).Round(time.Millisecond), 100*k.MatchRate, k.PickupETAAvgS, k.PickupETAP90S, 100*k.DriverUtilization)
		results = append(results, k)
	}
	fmt.Println()
	sim.MarkdownTable(os.Stdout, results)
	fmt.Printf("\nKPI rows appended to %s\n", filepath.Join(*outDir, "kpi_summary.csv"))
}
