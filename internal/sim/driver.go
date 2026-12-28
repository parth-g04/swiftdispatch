package sim

import (
	"context"
	"math"
	"math/rand"

	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/osrm"
)

type Phase int

const (
	PhaseIdle      Phase = iota // AVAILABLE: parked or wandering
	PhaseOffered                // waiting to answer an offer (keeps moving)
	PhaseToPickup               // ON_TRIP: driving to the pickup
	PhaseAtPickup               // ON_TRIP: loading
	PhaseToDropoff              // ON_TRIP: driving to the dropoff
)

// Arrival tells the caller the driver reached the end of its route.
type Arrival int

const (
	ArriveNone Arrival = iota
	ArriveWander
	ArrivePickup
	ArriveDropoff
)

// Driver is a simulated driver that moves along road geometry.
type Driver struct {
	ID          int64
	VehicleType string
	Pos         geo.Point
	Phase       Phase

	path        *geo.Path
	traveledM   float64
	freeSpeed   float64 // m/s from the router's duration
	parkedUntil float64 // simulated seconds since start

	// trip bookkeeping
	OrderID    string
	TripID     string
	Pickup     geo.Point
	Dropoff    geo.Point
	AcceptedAt float64
	ArrivedAt  float64
	PlannedETA int

	NextPingAt  float64
	OnTripSecs  float64
	OnlineSecs  float64
	RouteErrors int
}

// SetRoute starts following r.
func (d *Driver) SetRoute(r osrm.Route) {
	if len(r.Geometry) < 2 || r.DistanceMeters <= 0 {
		d.path = nil
		return
	}
	d.path = geo.NewPath(r.Geometry)
	d.traveledM = 0
	d.freeSpeed = 6.5
	if r.DurationSeconds > 0 {
		d.freeSpeed = r.DistanceMeters / r.DurationSeconds
	}
	// geometry length and reported distance differ slightly; scale speed so
	// that the trip takes the router's duration at factor 1.0
	if l := d.path.LengthMeters(); l > 0 && r.DistanceMeters > 0 {
		d.freeSpeed *= l / r.DistanceMeters
	}
}

func (d *Driver) HasRoute() bool { return d.path != nil }

// Advance moves the driver dt seconds at freeSpeed·speedFactor.
func (d *Driver) Advance(dt, speedFactor float64) bool {
	if d.path == nil {
		return false
	}
	d.traveledM += d.freeSpeed * speedFactor * dt
	d.Pos = d.path.PositionAt(d.traveledM)
	if d.traveledM >= d.path.LengthMeters() {
		d.path = nil
		return true
	}
	return false
}

// SpeedMps is the current driving speed (for pings).
func (d *Driver) SpeedMps(speedFactor float64) float64 {
	if d.path == nil {
		return 0
	}
	return d.freeSpeed * speedFactor
}

// WanderTarget picks a random destination for an idle driver.
func WanderTarget(rng *rand.Rand, from geo.Point, radiusM float64, box geo.BBox) geo.Point {
	r := radiusM * math.Sqrt(rng.Float64())
	a := rng.Float64() * 2 * math.Pi
	return box.Clamp(geo.Offset(from, r*math.Cos(a), r*math.Sin(a)))
}

// WanderTarget: with probability hotspot_bias head toward a hotspot (only if
// it is within 2× the wander radius), otherwise a random nearby point.
func (s *Scenario) WanderTarget(rng *rand.Rand, from geo.Point) geo.Point {
	if rng.Float64() < s.Drivers.HotspotBias {
		if hp, ok := s.HotspotPoint(rng); ok && geo.HaversineMeters(from, hp) < 2*s.Drivers.WanderRadiusM {
			return hp
		}
	}
	return WanderTarget(rng, from, s.Drivers.WanderRadiusM, s.BBox())
}

// AcceptProbability: base 0.85, decreasing linearly with pickup ETA,
// floored at 20 % of base.
func AcceptProbability(base, scaleS float64, etaS int) float64 {
	p := base * (1 - float64(etaS)/scaleS)
	return math.Max(base*0.2, math.Min(base, p))
}

// RouteOrStraight asks the router and falls back to a straight segment so a
// single routing failure never freezes a driver.
func RouteOrStraight(ctx context.Context, r osrm.Router, from, to geo.Point) (osrm.Route, bool) {
	rt, err := r.Route(ctx, from, to)
	if err == nil && len(rt.Geometry) >= 2 {
		return rt, true
	}
	d := geo.HaversineMeters(from, to) * 1.3
	return osrm.Route{DistanceMeters: d, DurationSeconds: d / 6.5, Geometry: []geo.Point{from, to}}, false
}
