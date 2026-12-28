// Package fleet tracks live driver state: position, H3 res-8 cell, status
// and offer locks. Mem is an in-memory implementation whose semantics mirror
// the Redis Lua scripts in scripts/lua exactly (internal/redisx is the Redis
// implementation used by the services).
package fleet

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/geo"
)

type Status string

const (
	Offline   Status = "OFFLINE"
	Available Status = "AVAILABLE"
	Offered   Status = "OFFERED"
	OnTrip    Status = "ON_TRIP"
)

var ErrWrongState = errors.New("fleet: driver in wrong state")

// Driver is a snapshot of one driver.
type Driver struct {
	ID          int64     `json:"id"`
	Pos         geo.Point `json:"pos"`
	Cell        string    `json:"cell8"`
	VehicleType string    `json:"vehicle_type"`
	Status      Status    `json:"status"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Index is the read side used by candidate generation.
type Index interface {
	// AvailableInCells returns AVAILABLE drivers of the vehicle type located
	// in any of the given res-8 cells, sorted by id.
	AvailableInCells(ctx context.Context, vehicle string, cells []string) ([]Driver, error)
}

// Locker is the write side used by the offer flow.
type Locker interface {
	// LockForOffer atomically: status AVAILABLE and no lock → lock (NX, ttl),
	// status OFFERED, removed from its cell set. Returns false otherwise.
	LockForOffer(ctx context.Context, driverID int64, orderID string, ttl time.Duration) (bool, error)
	// Release: if the lock is held for orderID (or has expired) and the
	// driver is OFFERED → AVAILABLE and back into its cell set.
	Release(ctx context.Context, driverID int64, orderID string) error
	// StartTrip: OFFERED → ON_TRIP, lock removed.
	StartTrip(ctx context.Context, driverID int64, orderID string) error
	// EndTrip: ON_TRIP → AVAILABLE.
	EndTrip(ctx context.Context, driverID int64) error
}

type lock struct {
	orderID string
	expires time.Time
}

// Mem is a goroutine-safe in-memory fleet.
type Mem struct {
	Clock   clock.Clock
	mu      sync.Mutex
	drivers map[int64]*Driver
	cells   map[string]map[int64]struct{} // "vehicle|cell" -> ids (AVAILABLE only)
	locks   map[int64]lock
}

func NewMem(c clock.Clock) *Mem {
	return &Mem{Clock: c, drivers: map[int64]*Driver{}, cells: map[string]map[int64]struct{}{}, locks: map[int64]lock{}}
}

func cellKey(vehicle, cell string) string { return vehicle + "|" + cell }

func (m *Mem) addToCell(d *Driver) {
	k := cellKey(d.VehicleType, d.Cell)
	s := m.cells[k]
	if s == nil {
		s = map[int64]struct{}{}
		m.cells[k] = s
	}
	s[d.ID] = struct{}{}
}

func (m *Mem) removeFromCell(d *Driver) {
	k := cellKey(d.VehicleType, d.Cell)
	if s := m.cells[k]; s != nil {
		delete(s, d.ID)
		if len(s) == 0 {
			delete(m.cells, k)
		}
	}
}

func (m *Mem) lockHeld(id int64, now time.Time) (lock, bool) {
	l, ok := m.locks[id]
	if ok && !now.Before(l.expires) {
		delete(m.locks, id)
		return lock{}, false
	}
	return l, ok
}

// Move mirrors move_driver.lua: update position; if status is non-empty it
// replaces the current status (used for going online/offline); keep the
// cell set consistent; heal OFFERED drivers whose lock expired.
func (m *Mem) Move(id int64, pos geo.Point, cell, vehicle string, status Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Clock.Now()
	d, ok := m.drivers[id]
	if !ok {
		d = &Driver{ID: id, Status: Offline}
		m.drivers[id] = d
		if status == "" {
			status = Available
		}
	}
	if d.Status == Available {
		m.removeFromCell(d)
	}
	d.Pos, d.Cell, d.UpdatedAt = pos, cell, now
	if vehicle != "" {
		d.VehicleType = vehicle
	}
	if status != "" {
		d.Status = status
	}
	if d.Status == Offered {
		if _, held := m.lockHeld(id, now); !held {
			d.Status = Available // self-heal: offer lock expired
		}
	}
	if d.Status == Available {
		m.addToCell(d)
	}
}

func (m *Mem) Get(id int64) (Driver, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.drivers[id]
	if !ok {
		return Driver{}, false
	}
	return *d, true
}

func (m *Mem) AvailableInCells(_ context.Context, vehicle string, cells []string) ([]Driver, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Driver
	for _, c := range cells {
		for id := range m.cells[cellKey(vehicle, c)] {
			out = append(out, *m.drivers[id])
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *Mem) LockForOffer(_ context.Context, id int64, orderID string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Clock.Now()
	d, ok := m.drivers[id]
	if !ok || d.Status != Available {
		return false, nil
	}
	if _, held := m.lockHeld(id, now); held {
		return false, nil
	}
	m.locks[id] = lock{orderID: orderID, expires: now.Add(ttl)}
	m.removeFromCell(d)
	d.Status = Offered
	return true, nil
}

func (m *Mem) Release(_ context.Context, id int64, orderID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Clock.Now()
	d, ok := m.drivers[id]
	if !ok {
		return nil
	}
	if l, held := m.lockHeld(id, now); held {
		if l.orderID != orderID {
			return nil // someone else's offer; leave it alone
		}
		delete(m.locks, id)
	}
	if d.Status == Offered {
		d.Status = Available
		m.addToCell(d)
	}
	return nil
}

func (m *Mem) StartTrip(_ context.Context, id int64, orderID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.drivers[id]
	if !ok || d.Status != Offered {
		return ErrWrongState
	}
	if l, held := m.lockHeld(id, m.Clock.Now()); held && l.orderID != orderID {
		return ErrWrongState
	}
	delete(m.locks, id)
	d.Status = OnTrip
	return nil
}

func (m *Mem) EndTrip(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.drivers[id]
	if !ok {
		return nil
	}
	if d.Status == OnTrip {
		d.Status = Available
		m.addToCell(d)
	}
	return nil
}

// Snapshot returns all drivers sorted by id.
func (m *Mem) Snapshot() []Driver {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Driver, 0, len(m.drivers))
	for _, d := range m.drivers {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// AvailableByCell counts AVAILABLE drivers per res-8 cell (all vehicles).
func (m *Mem) AvailableByCell() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	for _, d := range m.drivers {
		if d.Status == Available {
			out[d.Cell]++
		}
	}
	return out
}
