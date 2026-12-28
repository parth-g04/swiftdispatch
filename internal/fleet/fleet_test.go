package fleet

import (
	"context"
	"testing"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/geo"
)

func TestOfferLifecycle(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewManual(time.Unix(0, 0))
	m := NewMem(clk)
	m.Move(1, geo.Point{Lat: 21.1, Lng: 79.1}, "c1", "3W", "")
	if d, _ := m.Get(1); d.Status != Available {
		t.Fatal("new driver should be available")
	}
	got, _ := m.AvailableInCells(ctx, "3W", []string{"c1"})
	if len(got) != 1 {
		t.Fatal("cell index")
	}
	if got, _ := m.AvailableInCells(ctx, "2W", []string{"c1"}); len(got) != 0 {
		t.Fatal("vehicle filter")
	}
	ok, _ := m.LockForOffer(ctx, 1, "o1", 15*time.Second)
	if !ok {
		t.Fatal("lock")
	}
	if ok, _ := m.LockForOffer(ctx, 1, "o2", 15*time.Second); ok {
		t.Fatal("second lock must fail")
	}
	if got, _ := m.AvailableInCells(ctx, "3W", []string{"c1"}); len(got) != 0 {
		t.Fatal("offered driver must leave the cell set")
	}
	// moving keeps OFFERED and does not re-add to the set
	m.Move(1, geo.Point{Lat: 21.2, Lng: 79.2}, "c2", "", "")
	if got, _ := m.AvailableInCells(ctx, "3W", []string{"c1", "c2"}); len(got) != 0 {
		t.Fatal("offered driver re-added by ping")
	}
	m.Release(ctx, 1, "other") // wrong order: no-op
	if d, _ := m.Get(1); d.Status != Offered {
		t.Fatal("release by wrong order must be ignored")
	}
	if err := m.StartTrip(ctx, 1, "o1"); err != nil {
		t.Fatal(err)
	}
	if err := m.StartTrip(ctx, 1, "o1"); err == nil {
		t.Fatal("start twice")
	}
	m.EndTrip(ctx, 1)
	if got, _ := m.AvailableInCells(ctx, "3W", []string{"c2"}); len(got) != 1 {
		t.Fatal("end trip should return driver to the new cell")
	}
	// decline path
	m.LockForOffer(ctx, 1, "o3", 15*time.Second)
	m.Release(ctx, 1, "o3")
	if d, _ := m.Get(1); d.Status != Available {
		t.Fatal("release")
	}
}

func TestExpiredLockSelfHeals(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewManual(time.Unix(0, 0))
	m := NewMem(clk)
	m.Move(5, geo.Point{}, "c", "2W", "")
	m.LockForOffer(ctx, 5, "o", 15*time.Second)
	clk.Advance(16 * time.Second)
	m.Move(5, geo.Point{}, "c", "", "")
	if d, _ := m.Get(5); d.Status != Available {
		t.Fatalf("status %s", d.Status)
	}
	m.Move(5, geo.Point{}, "c", "", Offline)
	if got, _ := m.AvailableInCells(ctx, "2W", []string{"c"}); len(got) != 0 {
		t.Fatal("offline driver must not be indexed")
	}
	if m.AvailableByCell()["c"] != 0 {
		t.Fatal("count")
	}
}
