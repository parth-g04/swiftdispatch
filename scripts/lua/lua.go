// Package lua embeds the Redis Lua scripts so services ship them inside
// the binary. Multi-key Redis updates happen only through these scripts
// (AGENTS.md rule 3).
package lua

import _ "embed"

var (
	//go:embed move_driver.lua
	MoveDriver string
	//go:embed offer_lock.lua
	OfferLock string
	//go:embed release_driver.lua
	ReleaseDriver string
	//go:embed start_trip.lua
	StartTrip string
	//go:embed end_trip.lua
	EndTrip string
	//go:embed lease.lua
	Lease string
	//go:embed surge_set.lua
	SurgeSet string
)
