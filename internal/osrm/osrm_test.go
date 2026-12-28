package osrm

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/geo"
)

func fakeOSRM(t *testing.T, calls *int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/route/v1/driving/"):
			enc := geo.EncodePolyline([]geo.Point{{21.14, 79.08}, {21.15, 79.07}, {21.17, 79.05}}, 6)
			w.Write([]byte(`{"code":"Ok","routes":[{"distance":4321.5,"duration":512.3,"geometry":"` + enc + `"}]}`))
		case strings.HasPrefix(r.URL.Path, "/table/v1/driving/"):
			if r.URL.Query().Get("sources") != "0;1" || r.URL.Query().Get("destinations") != "2" {
				t.Errorf("bad table query %s", r.URL.RawQuery)
			}
			w.Write([]byte(`{"code":"Ok","durations":[[120.5],[null]]}`))
		case strings.HasPrefix(r.URL.Path, "/nearest/v1/driving/"):
			w.Write([]byte(`{"code":"Ok","waypoints":[{"location":[79.081,21.141]}]}`))
		default:
			w.WriteHeader(400)
			w.Write([]byte(`{"code":"InvalidUrl","message":"nope"}`))
		}
	}))
}

func TestClient(t *testing.T) {
	calls := 0
	srv := fakeOSRM(t, &calls)
	defer srv.Close()
	c := NewClient(srv.URL)
	var observed []string
	c.Observe = func(op string, _ time.Duration) { observed = append(observed, op) }
	ctx := context.Background()

	r, err := c.Route(ctx, geo.Point{21.14, 79.08}, geo.Point{21.17, 79.05})
	if err != nil || r.DistanceMeters != 4321.5 || len(r.Geometry) != 3 || math.Abs(r.Geometry[2].Lng-79.05) > 1e-9 {
		t.Fatalf("route %+v %v", r, err)
	}
	m, err := c.Table(ctx, []geo.Point{{21.1, 79.0}, {21.2, 79.1}}, []geo.Point{{21.15, 79.05}})
	if err != nil || m[0][0] != 120.5 || !math.IsInf(m[1][0], 1) {
		t.Fatalf("table %v %v", m, err)
	}
	n, err := c.Nearest(ctx, geo.Point{21.14, 79.08})
	if err != nil || n.Lat != 21.141 || n.Lng != 79.081 {
		t.Fatalf("nearest %+v %v", n, err)
	}
	c.Profile = "bogus"
	if _, err := c.Nearest(ctx, geo.Point{}); err == nil {
		t.Fatal("expected error on bad profile")
	}
	if len(observed) != 4 {
		t.Fatalf("observe hook %v", observed)
	}
}

func TestSyntheticConsistent(t *testing.T) {
	s := NewSynthetic(geo.NagpurBBox)
	a, b := geo.Point{21.10, 79.00}, geo.Point{21.20, 79.15}
	r, _ := s.Route(context.Background(), a, b)
	m, _ := s.Table(context.Background(), []geo.Point{a}, []geo.Point{b})
	if math.Abs(r.DurationSeconds-m[0][0]) > 1e-6 {
		t.Fatalf("route %v vs table %v", r.DurationSeconds, m[0][0])
	}
	if r.DistanceMeters < geo.HaversineMeters(a, b) {
		t.Fatal("road distance must be >= straight line")
	}
	p, _ := s.Nearest(context.Background(), geo.Point{30, 90})
	if !geo.NagpurBBox.Contains(p) {
		t.Fatal("nearest should clamp to bbox")
	}
}

type countingRouter struct {
	Synthetic
	calls int
	sizes [][2]int
}

func (c *countingRouter) Table(ctx context.Context, s, d []geo.Point) ([][]float64, error) {
	c.calls++
	c.sizes = append(c.sizes, [2]int{len(s), len(d)})
	return c.Synthetic.Table(ctx, s, d)
}

func TestETACacheSingleCallAndTTL(t *testing.T) {
	r := &countingRouter{Synthetic: *NewSynthetic(geo.BBox{})}
	clk := clock.NewManual(time.Unix(1000, 0))
	c := NewETACache(r, clk, 30*time.Second)
	src := []geo.Point{{21.10, 79.00}, {21.11, 79.01}}
	dst := []geo.Point{{21.12, 79.02}, {21.13, 79.03}, {21.14, 79.04}}
	sc := []string{"s1", "s2"}
	dc := []string{"d1", "d2", "d3"}
	m1, err := c.Matrix(context.Background(), src, sc, dst, dc)
	if err != nil || r.calls != 1 || r.sizes[0] != [2]int{2, 3} {
		t.Fatalf("first: calls=%d sizes=%v err=%v", r.calls, r.sizes, err)
	}
	m2, _ := c.Matrix(context.Background(), src, sc, dst, dc)
	if r.calls != 1 || m2[1][2] != m1[1][2] {
		t.Fatal("second call should be fully cached")
	}
	// one new destination -> one call of size 2x1
	dst2 := append(dst, geo.Point{21.2, 79.1})
	dc2 := append(dc, "d4")
	c.Matrix(context.Background(), src, sc, dst2, dc2)
	if r.calls != 2 || r.sizes[1] != [2]int{2, 1} {
		t.Fatalf("partial: %v", r.sizes)
	}
	clk.Advance(31 * time.Second)
	c.Matrix(context.Background(), src, sc, dst, dc)
	if r.calls != 3 {
		t.Fatal("TTL expiry should trigger a refresh")
	}
}
