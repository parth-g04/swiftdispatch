//go:build integration

package osrm

import (
	"context"
	"os"
	"testing"

	"swiftdispatch/internal/geo"
)

// Runs against the docker-compose osrm-backend: `make test-integration`.
func TestOSRMContainer(t *testing.T) {
	base := os.Getenv("OSRM_URL")
	if base == "" {
		base = "http://localhost:5000"
	}
	c := NewClient(base)
	ctx := context.Background()
	if _, err := c.Nearest(ctx, geo.Point{Lat: 21.14, Lng: 79.08}); err != nil {
		t.Skipf("OSRM not reachable at %s (run make osrm-prepare && make up): %v", base, err)
	}
	a, b := geo.Point{Lat: 21.14, Lng: 79.08}, geo.Point{Lat: 21.17, Lng: 79.05}
	r, err := c.Route(ctx, a, b)
	if err != nil {
		t.Fatal(err)
	}
	if r.DistanceMeters < geo.HaversineMeters(a, b) || len(r.Geometry) < 2 {
		t.Fatalf("suspicious route %+v", r)
	}
	m, err := c.Table(ctx, []geo.Point{a, b}, []geo.Point{b, a})
	if err != nil || m[0][1] != 0 && m[0][1] > 60 {
		t.Fatalf("table %v %v", m, err)
	}
	if m[0][0] <= 0 {
		t.Fatalf("a->b should take time: %v", m)
	}
	n, err := c.Nearest(ctx, a)
	if err != nil || geo.HaversineMeters(n, a) > 1000 {
		t.Fatalf("nearest %v %v", n, err)
	}
}
