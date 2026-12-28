package history

import (
	"strings"
	"testing"
	"time"
)

func TestPartitionDDL(t *testing.T) {
	ist := time.FixedZone("IST", 19800)
	// 02:00 IST on the 16th is 20:30 UTC on the 15th -> UTC partition of the 15th
	name, ddl := PartitionDDL(time.Date(2024, 3, 16, 2, 0, 0, 0, ist))
	if name != "location_history_20240315" {
		t.Fatal(name)
	}
	if !strings.Contains(ddl, "FROM ('2024-03-15 00:00:00Z') TO ('2024-03-16 00:00:00Z')") {
		t.Fatal(ddl)
	}
}
