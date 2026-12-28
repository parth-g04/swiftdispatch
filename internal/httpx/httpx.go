// Package httpx has the small HTTP helpers every service shares: JSON
// encoding, error mapping, logging/recovery middleware, health endpoint
// and graceful shutdown.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"swiftdispatch/internal/orders"
)

func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type errorBody struct {
	Error string `json:"error"`
}

func Error(w http.ResponseWriter, status int, msg string) {
	JSON(w, status, errorBody{Error: msg})
}

// DomainError maps domain errors to HTTP status codes.
func DomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, orders.ErrNotFound):
		Error(w, http.StatusNotFound, err.Error())
	case errors.Is(err, orders.ErrInvalid):
		Error(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, orders.ErrQuoteExpired):
		Error(w, http.StatusGone, err.Error())
	case errors.Is(err, orders.ErrConflict), errors.Is(err, orders.ErrIllegalTransition):
		Error(w, http.StatusConflict, err.Error())
	default:
		slog.Error("internal error", "err", err)
		Error(w, http.StatusInternalServerError, "internal error")
	}
}

// Decode reads a JSON body (max 1 MiB), rejecting unknown fields.
func Decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.Join(orders.ErrInvalid, err)
	}
	return nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Middleware logs slow or failed requests and recovers from panics.
// WebSocket upgrade requests are passed through untouched.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic", "path", r.URL.Path, "panic", rec)
				Error(w, http.StatusInternalServerError, "internal error")
				return
			}
			if d := time.Since(start); sw.status >= 500 || d > time.Second {
				slog.Warn("request", "method", r.Method, "path", r.URL.Path, "status", sw.status, "ms", d.Milliseconds())
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

// Health registers GET /healthz.
func Health(mux *http.ServeMux, check func(context.Context) error) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if check != nil {
			if err := check(ctx); err != nil {
				Error(w, http.StatusServiceUnavailable, err.Error())
				return
			}
		}
		JSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
}

// SignalContext is cancelled on SIGINT/SIGTERM.
func SignalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// Serve runs the server until ctx is cancelled, then shuts down gracefully.
func Serve(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", addr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}

// SetupLogging installs a JSON slog handler tagged with the service name.
func SetupLogging(service string) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})).With("svc", service))
}
