// Package history writes raw driver pings into the daily-partitioned
// location_history table with COPY, creating partitions on demand.
package history

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Row struct {
	DriverID int64
	TS       time.Time
	Lat, Lng float64
	SpeedMps float32
}

type Writer struct {
	Pool *pgxpool.Pool
	mu   sync.Mutex
	made map[string]bool
}

func NewWriter(pool *pgxpool.Pool) *Writer { return &Writer{Pool: pool, made: map[string]bool{}} }

// PartitionName for a UTC day, e.g. location_history_20240315.
func PartitionName(day time.Time) string { return "location_history_" + day.UTC().Format("20060102") }

// PartitionDDL returns the CREATE statement for the day containing t.
func PartitionDDL(t time.Time) (name, ddl string) {
	d := t.UTC().Truncate(24 * time.Hour)
	name = PartitionName(d)
	ddl = fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF location_history FOR VALUES FROM ('%s') TO ('%s')`,
		name, d.Format("2006-01-02 15:04:05Z07:00"), d.Add(24*time.Hour).Format("2006-01-02 15:04:05Z07:00"))
	return name, ddl
}

// EnsurePartition creates the partition for t's day once per process.
func (w *Writer) EnsurePartition(ctx context.Context, t time.Time) error {
	name, ddl := PartitionDDL(t)
	w.mu.Lock()
	done := w.made[name]
	w.mu.Unlock()
	if done {
		return nil
	}
	if _, err := w.Pool.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("create partition %s: %w", name, err)
	}
	w.mu.Lock()
	w.made[name] = true
	w.mu.Unlock()
	return nil
}

// Insert ensures partitions exist and COPYs the rows.
func (w *Writer) Insert(ctx context.Context, rows []Row) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	seen := map[string]bool{}
	data := make([][]any, 0, len(rows))
	for _, r := range rows {
		name, _ := PartitionDDL(r.TS)
		if !seen[name] {
			seen[name] = true
			if err := w.EnsurePartition(ctx, r.TS); err != nil {
				return 0, err
			}
		}
		data = append(data, []any{r.DriverID, r.TS, r.Lat, r.Lng, r.SpeedMps})
	}
	return w.Pool.CopyFrom(ctx, pgx.Identifier{"location_history"},
		[]string{"driver_id", "ts", "lat", "lng", "speed_mps"}, pgx.CopyFromRows(data))
}
