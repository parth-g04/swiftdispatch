package osrm

import (
	"context"
	"sync"
	"time"

	"swiftdispatch/internal/clock"
	"swiftdispatch/internal/geo"
)

// ETACache wraps a Router's Table call with a cache keyed by
// (driver cell, pickup cell), TTL 30 s by default (ARCHITECTURE.md §4).
// For every batch it issues at most one Table request covering exactly the
// sources and destinations that have at least one uncached pair.
type ETACache struct {
	Router Router
	Clock  clock.Clock
	TTL    time.Duration

	mu      sync.Mutex
	entries map[[2]string]cacheEntry
	Hits    int64
	Misses  int64
	Calls   int64
}

type cacheEntry struct {
	seconds float64
	expires time.Time
}

func NewETACache(r Router, c clock.Clock, ttl time.Duration) *ETACache {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &ETACache{Router: r, Clock: c, TTL: ttl, entries: map[[2]string]cacheEntry{}}
}

// Matrix returns ETA seconds for every (source i, destination j).
// srcCells/dstCells are the H3 res-8 cells of the points (cache keys).
func (c *ETACache) Matrix(ctx context.Context, src []geo.Point, srcCells []string, dst []geo.Point, dstCells []string) ([][]float64, error) {
	now := c.Clock.Now()
	out := make([][]float64, len(src))
	needSrc := map[int]bool{}
	needDst := map[int]bool{}
	c.mu.Lock()
	for i := range src {
		out[i] = make([]float64, len(dst))
		for j := range dst {
			if e, ok := c.entries[[2]string{srcCells[i], dstCells[j]}]; ok && now.Before(e.expires) {
				out[i][j] = e.seconds
				c.Hits++
			} else {
				out[i][j] = -1
				needSrc[i] = true
				needDst[j] = true
				c.Misses++
			}
		}
	}
	if len(c.entries) > 200_000 {
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
	}
	c.mu.Unlock()
	if len(needSrc) == 0 {
		return out, nil
	}
	si := sortedKeys(needSrc)
	dj := sortedKeys(needDst)
	sp := make([]geo.Point, len(si))
	for k, i := range si {
		sp[k] = src[i]
	}
	dp := make([]geo.Point, len(dj))
	for k, j := range dj {
		dp[k] = dst[j]
	}
	m, err := c.Router.Table(ctx, sp, dp)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.Calls++
	for a, i := range si {
		for b, j := range dj {
			v := m[a][b]
			// cache every computed pair, but only fill cells that were missing
			c.entries[[2]string{srcCells[i], dstCells[j]}] = cacheEntry{seconds: v, expires: now.Add(c.TTL)}
			if out[i][j] < 0 {
				out[i][j] = v
			}
		}
	}
	c.mu.Unlock()
	return out, nil
}

func sortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// insertion sort: small slices, deterministic order
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
