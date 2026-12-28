package sim

import (
	"math"
	"math/rand"
	"sort"

	"swiftdispatch/internal/geo"
)

// Demand generates order requests from a non-homogeneous Poisson process:
// in each step of dt seconds the number of new orders is Poisson(λ(t)·dt)
// with λ(t) = orders_per_min/60 · hour_curve(hour) · event factor.
// Pickup locations come from weighted hotspots (Gaussian around the
// centre) or uniformly from the city box.
type Demand struct {
	sc  *Scenario
	rng *rand.Rand
	box geo.BBox
	cum []float64 // cumulative hotspot weights
	veh []string
	vcw []float64
}

type OrderRequest struct {
	Pickup, Dropoff geo.Point
	VehicleType     string
	Hotspot         string
	PatienceS       float64
	U               float64 // uniform draw for the price-elasticity decision
}

func NewDemand(sc *Scenario, rng *rand.Rand) *Demand {
	d := &Demand{sc: sc, rng: rng, box: sc.BBox()}
	total := 0.0
	for _, h := range sc.Demand.Hotspots {
		total += h.Weight
		d.cum = append(d.cum, total)
	}
	d.veh, d.vcw = cumulative(sc.Demand.VehicleMix)
	return d
}

func cumulative(mix map[string]float64) ([]string, []float64) {
	keys := make([]string, 0, len(mix))
	for k := range mix {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var cw []float64
	t := 0.0
	for _, k := range keys {
		t += mix[k]
		cw = append(cw, t)
	}
	return keys, cw
}

func pick(rng *rand.Rand, keys []string, cw []float64) string {
	x := rng.Float64() * cw[len(cw)-1]
	for i, c := range cw {
		if x < c {
			return keys[i]
		}
	}
	return keys[len(keys)-1]
}

// Poisson draws from Poisson(lambda) (Knuth for small λ, normal approx above 30).
func Poisson(rng *rand.Rand, lambda float64) int {
	if lambda <= 0 {
		return 0
	}
	if lambda > 30 {
		n := int(math.Round(lambda + math.Sqrt(lambda)*rng.NormFloat64()))
		return max(n, 0)
	}
	l := math.Exp(-lambda)
	k, p := 0, 1.0
	for {
		p *= rng.Float64()
		if p <= l {
			return k
		}
		k++
	}
}

// Rate returns λ in orders per second at minute `min`.
func (d *Demand) Rate(min float64) float64 {
	_, f := d.sc.Factors(min)
	return d.sc.Demand.OrdersPerMin / 60 * f
}

// Step returns the orders created during [min, min+dtSeconds).
func (d *Demand) Step(min, dtSeconds float64) []OrderRequest {
	n := Poisson(d.rng, d.Rate(min)*dtSeconds)
	out := make([]OrderRequest, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, d.one())
	}
	return out
}

func (d *Demand) one() OrderRequest {
	var r OrderRequest
	if len(d.cum) > 0 && d.rng.Float64() >= d.sc.Demand.UniformShare {
		x := d.rng.Float64() * d.cum[len(d.cum)-1]
		h := d.sc.Demand.Hotspots[len(d.cum)-1]
		for i, c := range d.cum {
			if x < c {
				h = d.sc.Demand.Hotspots[i]
				break
			}
		}
		r.Hotspot = h.Name
		r.Pickup = d.box.Clamp(geo.Offset(geo.Point{Lat: h.Lat, Lng: h.Lng}, d.rng.NormFloat64()*h.RadiusM/2, d.rng.NormFloat64()*h.RadiusM/2))
	} else {
		r.Pickup = d.box.Random(d.rng)
	}
	dist := d.sc.Demand.TripMinM + d.rng.Float64()*(d.sc.Demand.TripMaxM-d.sc.Demand.TripMinM)
	ang := d.rng.Float64() * 2 * math.Pi
	r.Dropoff = d.box.Clamp(geo.Offset(r.Pickup, dist*math.Cos(ang), dist*math.Sin(ang)))
	r.VehicleType = pick(d.rng, d.veh, d.vcw)
	r.PatienceS = d.rng.ExpFloat64() * d.sc.Demand.PatienceMeanS
	r.U = d.rng.Float64()
	return r
}

// HotspotPoint returns a point near a weight-chosen hotspot (drivers use it
// to position themselves where demand usually is). ok=false if none exist.
func (s *Scenario) HotspotPoint(rng *rand.Rand) (geo.Point, bool) {
	hs := s.Demand.Hotspots
	if len(hs) == 0 {
		return geo.Point{}, false
	}
	total := 0.0
	for _, h := range hs {
		total += h.Weight
	}
	x := rng.Float64() * total
	h := hs[len(hs)-1]
	for _, c := range hs {
		if x < c.Weight {
			h = c
			break
		}
		x -= c.Weight
	}
	p := geo.Offset(geo.Point{Lat: h.Lat, Lng: h.Lng}, rng.NormFloat64()*h.RadiusM, rng.NormFloat64()*h.RadiusM)
	return s.BBox().Clamp(p), true
}
