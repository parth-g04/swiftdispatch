package ops

import (
	"encoding/json"
	"testing"
)

func TestSnapshotThenDeltas(t *testing.T) {
	c := NewClient()
	w := &World{TS: 1, Drivers: []DriverPos{{1, 79.1, 21.1, 0}, {2, 79.2, 21.2, 0}, {3, 79.3, 21.3, 2}}}
	f := c.Next(w)
	if f.Type != "snapshot" || len(f.Drivers.ID) != 3 || f.Total != 3 {
		t.Fatalf("snapshot %+v", f)
	}
	// driver 1 moves, driver 2 unchanged, driver 3 goes away, driver 4 appears
	w = &World{TS: 2, Drivers: []DriverPos{{1, 79.11, 21.1, 0}, {2, 79.2, 21.2, 0}, {4, 79.4, 21.4, 1}}}
	f = c.Next(w)
	if f.Type != "delta" || len(f.Drivers.ID) != 2 || f.Drivers.ID[0] != 1 || f.Drivers.ID[1] != 4 {
		t.Fatalf("delta %+v", f.Drivers)
	}
	if len(f.Removed) != 1 || f.Removed[0] != 3 {
		t.Fatalf("removed %v", f.Removed)
	}
	// nothing changes -> empty delta
	f = c.Next(w)
	if len(f.Drivers.ID) != 0 || len(f.Removed) != 0 {
		t.Fatal("expected empty delta")
	}
	b, _ := json.Marshal(f)
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("invalid json %s: %v", b, err)
	}
}

func TestColumnsJSON(t *testing.T) {
	var c Columns
	c.add(DriverPos{ID: 42, Lng: 79.08812, Lat: -21.5, Status: 2})
	b, _ := json.Marshal(c)
	want := `{"id":[42],"lng":[79.08812],"lat":[-21.50000],"s":[2]}`
	if string(b) != want {
		t.Fatalf("%s", b)
	}
	b, _ = json.Marshal(Columns{})
	if string(b) != `{"id":[],"lng":[],"lat":[],"s":[]}` {
		t.Fatalf("%s", b)
	}
}

func TestSample(t *testing.T) {
	var all []DriverPos
	for i := int64(1); i <= 1000; i++ {
		all = append(all, DriverPos{ID: i})
	}
	s := Sample(all, 100)
	if len(s) > 100 || len(s) < 90 {
		t.Fatalf("sampled %d", len(s))
	}
	if len(Sample(all, 0)) != 1000 {
		t.Fatal("no limit")
	}
}
