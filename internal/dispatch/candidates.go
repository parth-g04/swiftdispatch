package dispatch

import (
	"context"
	"sort"

	"swiftdispatch/internal/fleet"
	"swiftdispatch/internal/geo"
)

// Candidates implements ARCHITECTURE.md §4 candidate generation: expand
// gridDisk(cell8, k) for k = 1..maxK until at least `want` eligible
// AVAILABLE drivers of the right vehicle type are found, then keep the
// `want` nearest by haversine. Each ring is fetched once (only the new
// cells of ring k are queried).
func Candidates(ctx context.Context, idx fleet.Index, ix geo.Indexer, vehicle string, pickup geo.Point, cell8 string,
	want, maxK int, exclude func(int64) bool) ([]fleet.Driver, error) {

	seenCell := map[string]bool{}
	seenDriver := map[int64]bool{}
	var found []fleet.Driver
	for k := 1; k <= maxK; k++ {
		var fresh []string
		for _, c := range ix.Disk(cell8, k) {
			if !seenCell[c] {
				seenCell[c] = true
				fresh = append(fresh, c)
			}
		}
		ds, err := idx.AvailableInCells(ctx, vehicle, fresh)
		if err != nil {
			return nil, err
		}
		for _, d := range ds {
			if seenDriver[d.ID] || (exclude != nil && exclude(d.ID)) {
				continue
			}
			seenDriver[d.ID] = true
			found = append(found, d)
		}
		if len(found) >= want {
			break
		}
	}
	sort.Slice(found, func(i, j int) bool {
		di, dj := geo.HaversineMeters(found[i].Pos, pickup), geo.HaversineMeters(found[j].Pos, pickup)
		if di != dj {
			return di < dj
		}
		return found[i].ID < found[j].ID
	})
	if len(found) > want {
		found = found[:want]
	}
	return found, nil
}
