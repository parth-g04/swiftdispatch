// Package sim contains the city simulator: scenarios, the order demand
// model (non-homogeneous Poisson with hotspots), the driver movement model
// and the deterministic offline runner that wires the real dispatch,
// orders and pricing code together under a manual clock.
package sim

import (
	"fmt"
	"os"
	"time"

	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/yamlite"
)

type Hotspot struct {
	Name    string  `json:"name"`
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	Weight  float64 `json:"weight"`
	RadiusM float64 `json:"radius_m"`
}

type Event struct {
	Name         string  `json:"name"`
	StartMin     float64 `json:"start_min"`
	EndMin       float64 `json:"end_min"`
	SpeedFactor  float64 `json:"speed_factor"`
	DemandFactor float64 `json:"demand_factor"`
}

type Scenario struct {
	Name            string  `json:"name"`
	Seed            int64   `json:"seed"`
	DurationMinutes float64 `json:"duration_minutes"`
	WarmupMinutes   float64 `json:"warmup_minutes"` // KPIs ignore orders created before this
	StartHour       float64 `json:"start_hour"`
	City            struct {
		Name string    `json:"name"`
		BBox []float64 `json:"bbox"` // minLng, minLat, maxLng, maxLat
	} `json:"city"`
	Drivers struct {
		Count            int                `json:"count"`
		VehicleMix       map[string]float64 `json:"vehicle_mix"`
		PingIntervalS    float64            `json:"ping_interval_s"`
		AcceptanceBase   float64            `json:"acceptance_base"`
		AcceptanceETAS   float64            `json:"acceptance_eta_scale_s"` // p = base·(1 − eta/scale), floored
		NoResponseProb   float64            `json:"no_response_prob"`
		ResponseDelayMin float64            `json:"response_delay_min_s"`
		ResponseDelayMax float64            `json:"response_delay_max_s"`
		ParkProb         float64            `json:"park_prob"`
		WanderRadiusM    float64            `json:"wander_radius_m"`
		HotspotBias      float64            `json:"hotspot_bias"`     // share of drivers spawning / wandering toward hotspots
		SurgeChaseProb   float64            `json:"surge_chase_prob"` // idle drivers head to a nearby surging cell
		PickupDwellS     float64            `json:"pickup_dwell_s"`
	} `json:"drivers"`
	Demand struct {
		OrdersPerMin  float64            `json:"orders_per_min"`
		HourCurve     []float64          `json:"hour_curve"`
		VehicleMix    map[string]float64 `json:"vehicle_mix"`
		UniformShare  float64            `json:"uniform_share"`
		Hotspots      []Hotspot          `json:"hotspots"`
		PatienceMeanS float64            `json:"patience_mean_s"`
		TripMinM      float64            `json:"trip_min_m"`
		TripMaxM      float64            `json:"trip_max_m"`
	} `json:"demand"`
	Traffic struct {
		HourSpeedFactor []float64 `json:"hour_speed_factor"`
	} `json:"traffic"`
	Events []Event `json:"events"`
}

func LoadScenario(path string) (*Scenario, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Scenario
	if err := yamlite.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s.ApplyDefaults()
	return &s, s.Validate()
}

func (s *Scenario) ApplyDefaults() {
	def := func(p *float64, v float64) {
		if *p == 0 {
			*p = v
		}
	}
	def(&s.DurationMinutes, 60)
	if s.WarmupMinutes == 0 {
		s.WarmupMinutes = 10
	}
	if s.WarmupMinutes < 0 {
		s.WarmupMinutes = 0
	}
	if len(s.City.BBox) != 4 {
		b := geo.NagpurBBox
		s.City.BBox = []float64{b.MinLng, b.MinLat, b.MaxLng, b.MaxLat}
	}
	if s.Drivers.Count == 0 {
		s.Drivers.Count = 1000
	}
	if len(s.Drivers.VehicleMix) == 0 {
		s.Drivers.VehicleMix = map[string]float64{"2W": 0.45, "3W": 0.30, "TRUCK_S": 0.18, "TRUCK_L": 0.07}
	}
	def(&s.Drivers.PingIntervalS, 3)
	def(&s.Drivers.AcceptanceBase, 0.85)
	def(&s.Drivers.AcceptanceETAS, 1800)
	def(&s.Drivers.ResponseDelayMin, 2)
	def(&s.Drivers.ResponseDelayMax, 8)
	def(&s.Drivers.WanderRadiusM, 3000)
	def(&s.Drivers.PickupDwellS, 60)
	def(&s.Demand.OrdersPerMin, 30)
	if len(s.Demand.HourCurve) != 24 {
		s.Demand.HourCurve = DefaultHourCurve
	}
	if len(s.Demand.VehicleMix) == 0 {
		s.Demand.VehicleMix = s.Drivers.VehicleMix
	}
	def(&s.Demand.PatienceMeanS, 150)
	def(&s.Demand.TripMinM, 1500)
	def(&s.Demand.TripMaxM, 9000)
	if len(s.Traffic.HourSpeedFactor) != 24 {
		s.Traffic.HourSpeedFactor = DefaultHourSpeed
	}
	for i := range s.Demand.Hotspots {
		def(&s.Demand.Hotspots[i].Weight, 1)
		def(&s.Demand.Hotspots[i].RadiusM, 800)
	}
	for i := range s.Events {
		def(&s.Events[i].SpeedFactor, 1)
		def(&s.Events[i].DemandFactor, 1)
	}
}

func (s *Scenario) Validate() error {
	if s.City.BBox[0] >= s.City.BBox[2] || s.City.BBox[1] >= s.City.BBox[3] {
		return fmt.Errorf("scenario %s: bbox must be [minLng,minLat,maxLng,maxLat]", s.Name)
	}
	if s.Demand.UniformShare < 0 || s.Demand.UniformShare > 1 {
		return fmt.Errorf("scenario %s: uniform_share must be in [0,1]", s.Name)
	}
	if len(s.Demand.Hotspots) == 0 && s.Demand.UniformShare < 1 {
		s.Demand.UniformShare = 1
	}
	return nil
}

func (s *Scenario) BBox() geo.BBox {
	return geo.BBox{MinLng: s.City.BBox[0], MinLat: s.City.BBox[1], MaxLng: s.City.BBox[2], MaxLat: s.City.BBox[3]}
}

// Start returns the simulated start instant (fixed date so runs are reproducible).
func (s *Scenario) Start() time.Time {
	h := int(s.StartHour)
	m := int((s.StartHour - float64(h)) * 60)
	ist := time.FixedZone("IST", 5*3600+1800)
	return time.Date(2024, 3, 15, h, m, 0, 0, ist)
}

// Factors at simulated minute `min` since start.
func (s *Scenario) Factors(min float64) (speed, demand float64) {
	hour := int(s.StartHour+min/60) % 24
	speed = s.Traffic.HourSpeedFactor[hour]
	demand = s.Demand.HourCurve[hour]
	for _, e := range s.Events {
		if min >= e.StartMin && min < e.EndMin {
			speed *= e.SpeedFactor
			demand *= e.DemandFactor
		}
	}
	return
}

// DefaultHourCurve: relative order demand per hour of day (1.0 = base rate).
var DefaultHourCurve = []float64{
	0.15, 0.10, 0.08, 0.08, 0.10, 0.20, 0.40, 0.70, 1.00, 1.10, 1.10, 1.05,
	1.00, 0.95, 0.95, 1.00, 1.10, 1.30, 1.50, 1.40, 1.10, 0.80, 0.50, 0.30,
}

// DefaultHourSpeed: congestion factor on free-flow road speed.
var DefaultHourSpeed = []float64{
	1.00, 1.00, 1.00, 1.00, 1.00, 0.95, 0.85, 0.75, 0.65, 0.65, 0.75, 0.80,
	0.80, 0.80, 0.80, 0.75, 0.70, 0.60, 0.55, 0.60, 0.70, 0.80, 0.90, 0.95,
}
