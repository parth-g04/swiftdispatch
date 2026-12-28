package sim

import (
	"context"
	"math"
	"math/rand"
	"testing"

	"swiftdispatch/internal/dispatch"
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/osrm"
)

func TestLoadScenarios(t *testing.T) {
	for _, name := range []string{"normal_day", "rush_hour", "rain_event"} {
		sc, err := LoadScenario("../../scenarios/" + name + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		if sc.Name != name || sc.Drivers.Count == 0 || len(sc.Demand.Hotspots) == 0 || len(sc.Demand.HourCurve) != 24 {
			t.Fatalf("%s: %+v", name, sc)
		}
	}
	sc, _ := LoadScenario("../../scenarios/rain_event.yaml")
	speed, demand := sc.Factors(30) // inside the rain window
	base, baseD := sc.Factors(5)
	if math.Abs(speed/base-0.6) > 1e-9 || math.Abs(demand/baseD-1.6) > 1e-9 {
		t.Fatalf("rain factors speed %.2f demand %.2f", speed/base, demand/baseD)
	}
}

func TestPoissonMean(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, lambda := range []float64{0.3, 4, 50} {
		sum := 0
		n := 20000
		for i := 0; i < n; i++ {
			sum += Poisson(rng, lambda)
		}
		if m := float64(sum) / float64(n); math.Abs(m-lambda) > 0.05*lambda+0.02 {
			t.Fatalf("lambda %v: mean %v", lambda, m)
		}
	}
}

func TestDemandHotspotsAndMix(t *testing.T) {
	sc, _ := LoadScenario("../../scenarios/normal_day.yaml")
	d := NewDemand(sc, rand.New(rand.NewSource(3)))
	hot, n := 0, 0
	veh := map[string]int{}
	for i := 0; i < 600; i++ {
		for _, r := range d.Step(0, 60) {
			n++
			if r.Hotspot != "" {
				hot++
			}
			veh[r.VehicleType]++
			if !sc.BBox().Contains(r.Pickup) || !sc.BBox().Contains(r.Dropoff) {
				t.Fatal("order outside city box")
			}
		}
	}
	if share := float64(hot) / float64(n); math.Abs(share-(1-sc.Demand.UniformShare)) > 0.03 {
		t.Fatalf("hotspot share %.3f", share)
	}
	if f := float64(veh["2W"]) / float64(n); math.Abs(f-0.45) > 0.03 {
		t.Fatalf("2W share %.3f", f)
	}
}

func TestAcceptProbability(t *testing.T) {
	if AcceptProbability(0.85, 1800, 0) != 0.85 {
		t.Fatal("eta 0")
	}
	if p := AcceptProbability(0.85, 1800, 900); math.Abs(p-0.425) > 1e-9 {
		t.Fatalf("eta 900: %v", p)
	}
	if p := AcceptProbability(0.85, 1800, 5000); math.Abs(p-0.17) > 1e-9 {
		t.Fatalf("floor: %v", p)
	}
}

func TestDriverFollowsRoute(t *testing.T) {
	a := geo.Point{Lat: 21.10, Lng: 79.05}
	r, _ := osrm.NewSynthetic(geo.BBox{}).Route(context.Background(), a, geo.Point{Lat: 21.12, Lng: 79.07})
	d := &Driver{Pos: a}
	d.SetRoute(r)
	steps := 0
	for !d.Advance(1, 1) {
		steps++
		if steps > 10000 {
			t.Fatal("never arrived")
		}
	}
	if math.Abs(float64(steps+1)-r.DurationSeconds) > 2 {
		t.Fatalf("took %d s, router said %.0f s", steps+1, r.DurationSeconds)
	}
	if d.HasRoute() || geo.HaversineMeters(d.Pos, r.Geometry[2]) > 1 {
		t.Fatal("should stop at the destination")
	}
}

func smallScenario(t *testing.T) *Scenario {
	sc, err := LoadScenario("../../scenarios/rush_hour.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sc.Drivers.Count = 250
	sc.Demand.OrdersPerMin = 8
	sc.DurationMinutes = 20
	sc.WarmupMinutes = 5
	return sc
}

// AGENTS.md rule 2: same seed ⇒ same KPIs.
func TestOfflineDeterministic(t *testing.T) {
	for _, s := range dispatch.Strategies {
		var prints []string
		for i := 0; i < 2; i++ {
			sc := smallScenario(t)
			run := &Offline{Scenario: sc, Strategy: s, Router: osrm.NewSynthetic(sc.BBox()), RouterName: "synthetic",
				Indexer: geo.NewHexGrid(21.15), Seed: 7, Surge: true}
			k, ts, err := run.Run(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if k.OrdersCreated == 0 || k.Assigned == 0 || k.Delivered == 0 || len(ts) != 20 {
				t.Fatalf("%s: implausible run %+v", s, k)
			}
			if k.MatchRate <= 0 || k.MatchRate > 1 || k.DriverUtilization <= 0 || k.DriverUtilization >= 1 {
				t.Fatalf("%s: KPI out of range %+v", s, k)
			}
			prints = append(prints, k.BusinessFingerprint())
		}
		if prints[0] != prints[1] {
			t.Fatalf("%s not deterministic:\n%s\n%s", s, prints[0], prints[1])
		}
	}
}

func TestPercentile(t *testing.T) {
	xs := []float64{5, 1, 4, 2, 3, 6, 7, 8, 9, 10}
	if Percentile(xs, 50) != 5 || Percentile(xs, 90) != 9 || Percentile(nil, 90) != 0 {
		t.Fatal("percentile")
	}
}
