package pricing

import (
	"fmt"
	"math"
)

// FareRule is per vehicle type, in integer paise.
// Spec example (3W): base ₹50 + ₹12/km road distance + ₹1.5/min.
type FareRule struct {
	BasePaise   int64 `json:"base_paise"`
	PerKmPaise  int64 `json:"per_km_paise"`
	PerMinPaise int64 `json:"per_min_paise"`
}

var FareTable = map[string]FareRule{
	"2W":      {BasePaise: 3000, PerKmPaise: 800, PerMinPaise: 100},
	"3W":      {BasePaise: 5000, PerKmPaise: 1200, PerMinPaise: 150},
	"TRUCK_S": {BasePaise: 15000, PerKmPaise: 2000, PerMinPaise: 200},
	"TRUCK_L": {BasePaise: 30000, PerKmPaise: 3000, PerMinPaise: 300},
}

// VehicleTypes in a stable order.
var VehicleTypes = []string{"2W", "3W", "TRUCK_S", "TRUCK_L"}

func ValidVehicle(v string) bool { _, ok := FareTable[v]; return ok }

// MultiplierBasis converts 1.37 → 137 (rounded).
func MultiplierBasis(m float64) int64 { return int64(math.Round(m * 100)) }

// divRound divides non-negative a by positive b rounding half up.
func divRound(a, b int64) int64 { return (a + b/2) / b }

// Quote is the fare breakdown returned to customers.
type Quote struct {
	VehicleType     string `json:"vehicle_type"`
	DistanceMeters  int    `json:"distance_m"`
	DurationSeconds int    `json:"duration_s"`
	BaseFarePaise   int64  `json:"base_fare_paise"`
	SurgeBasis      int64  `json:"surge_basis"` // 125 = 1.25×
	FarePaise       int64  `json:"fare_paise"`
}

// Fare computes (base + perKm·km + perMin·min) × multiplier in integer paise.
func Fare(vehicle string, distanceMeters, durationSeconds int, surgeBasis int64) (Quote, error) {
	rule, ok := FareTable[vehicle]
	if !ok {
		return Quote{}, fmt.Errorf("pricing: unknown vehicle type %q", vehicle)
	}
	if distanceMeters < 0 || durationSeconds < 0 {
		return Quote{}, fmt.Errorf("pricing: negative distance or duration")
	}
	if surgeBasis < 100 {
		surgeBasis = 100
	}
	base := rule.BasePaise +
		divRound(rule.PerKmPaise*int64(distanceMeters), 1000) +
		divRound(rule.PerMinPaise*int64(durationSeconds), 60)
	return Quote{
		VehicleType: vehicle, DistanceMeters: distanceMeters, DurationSeconds: durationSeconds,
		BaseFarePaise: base, SurgeBasis: surgeBasis,
		FarePaise: divRound(base*surgeBasis, 100),
	}, nil
}
