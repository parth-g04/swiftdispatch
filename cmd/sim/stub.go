package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync/atomic"
	"time"
)

// runStub is the Phase 1 stand-in for location-svc: it accepts ping
// batches and prints the ingest rate every 5 s.
func runStub(ctx context.Context, addr string) {
	var pings, batches atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/driver/pings", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Pings []json.RawMessage `json:"pings"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pings.Add(int64(len(body.Pings)))
		batches.Add(1)
		w.WriteHeader(http.StatusAccepted)
	})
	srv := &http.Server{Addr: addr, Handler: mux}
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		var last int64
		for {
			select {
			case <-ctx.Done():
				srv.Close()
				return
			case <-t.C:
				n := pings.Load()
				log.Printf("stub: %.0f pings/s (%d total, %d batches)", float64(n-last)/5, n, batches.Load())
				last = n
			}
		}
	}()
	log.Printf("stub ping receiver on %s", addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
