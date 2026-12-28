package assignment

import (
	"fmt"
	"math/rand"
	"testing"
)

// bruteForce enumerates every injective mapping of the smaller side into the
// larger side and returns the minimum total cost. Only usable for n <= 8.
func bruteForce(cost [][]int64) int64 {
	rows := len(cost)
	if rows == 0 {
		return 0
	}
	cols := len(cost[0])
	best := inf
	if rows <= cols {
		usedCol := make([]bool, cols)
		var rec func(r int, acc int64)
		rec = func(r int, acc int64) {
			if r == rows {
				best = min(best, acc)
				return
			}
			for c := 0; c < cols; c++ {
				if !usedCol[c] {
					usedCol[c] = true
					rec(r+1, acc+cost[r][c])
					usedCol[c] = false
				}
			}
		}
		rec(0, 0)
	} else {
		usedRow := make([]bool, rows)
		var rec func(c int, acc int64)
		rec = func(c int, acc int64) {
			if c == cols {
				best = min(best, acc)
				return
			}
			for r := 0; r < rows; r++ {
				if !usedRow[r] {
					usedRow[r] = true
					rec(c+1, acc+cost[r][c])
					usedRow[r] = false
				}
			}
		}
		rec(0, 0)
	}
	return best
}

func checkValid(t *testing.T, cost [][]int64, assign []int) {
	t.Helper()
	rows, cols := len(cost), len(cost[0])
	if len(assign) != rows {
		t.Fatalf("assign has %d entries, want %d", len(assign), rows)
	}
	seen := map[int]bool{}
	assigned := 0
	for _, c := range assign {
		if c < 0 {
			continue
		}
		if c >= cols || seen[c] {
			t.Fatalf("invalid or duplicate column %d in %v", c, assign)
		}
		seen[c] = true
		assigned++
	}
	if assigned != min(rows, cols) {
		t.Fatalf("assigned %d pairs, want %d", assigned, min(rows, cols))
	}
}

// The 3×3 worked example from docs/HUNGARIAN.md.
func TestHandExample(t *testing.T) {
	cost := [][]int64{
		{4, 1, 3},
		{2, 0, 5},
		{3, 2, 2},
	}
	a := Solve(cost)
	checkValid(t, cost, a)
	if got := TotalCost(cost, a); got != 5 {
		t.Fatalf("total %d, want 5 (assign %v)", got, a)
	}
	// optimal: r0->c1 (1), r1->c0 (2), r2->c2 (2)
	if a[0] != 1 || a[1] != 0 || a[2] != 2 {
		t.Fatalf("assign %v", a)
	}
}

// Greedy gives the nearest driver to the first order and leaves the second
// order with a terrible driver; Hungarian finds the better global answer.
func TestBeatsGreedy(t *testing.T) {
	cost := [][]int64{ // rows = drivers, cols = orders
		{60, 70},
		{65, 900},
	}
	a := Solve(cost)
	if TotalCost(cost, a) != 135 { // d0->o1 (70) + d1->o0 (65)
		t.Fatalf("got %v", a)
	}
}

func TestEdgeCases(t *testing.T) {
	if Solve(nil) != nil {
		t.Fatal("nil")
	}
	a := Solve([][]int64{{}, {}})
	if a[0] != -1 || a[1] != -1 {
		t.Fatal("zero columns")
	}
	if a := Solve([][]int64{{7}}); a[0] != 0 {
		t.Fatal("1x1")
	}
	// negative costs
	cost := [][]int64{{-5, 0}, {0, -5}}
	if TotalCost(cost, Solve(cost)) != -10 {
		t.Fatal("negative")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("ragged matrix should panic")
		}
	}()
	Solve([][]int64{{1, 2}, {3}})
}

func TestForbiddenPairsAvoided(t *testing.T) {
	// order 1 can only be served by driver 2
	cost := [][]int64{
		{10, BigM},
		{12, BigM},
		{500, 40},
	}
	a := Solve(cost)
	if a[2] != 1 || a[0] != 0 || a[1] != -1 {
		t.Fatalf("assign %v", a)
	}
}

// Property test: 1,000 random matrices (square and rectangular, n <= 7,
// with some forbidden cells) must match brute force exactly.
func TestMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for iter := 0; iter < 1000; iter++ {
		rows := 1 + rng.Intn(7)
		cols := 1 + rng.Intn(7)
		cost := make([][]int64, rows)
		for r := range cost {
			cost[r] = make([]int64, cols)
			for c := range cost[r] {
				if rng.Float64() < 0.15 {
					cost[r][c] = BigM
				} else {
					cost[r][c] = int64(rng.Intn(1800))
				}
			}
		}
		a := Solve(cost)
		checkValid(t, cost, a)
		if got, want := TotalCost(cost, a), bruteForce(cost); got != want {
			t.Fatalf("iter %d (%dx%d): hungarian %d, brute force %d\n%v", iter, rows, cols, got, want, cost)
		}
	}
}

func randomSquare(n int, seed int64) [][]int64 {
	rng := rand.New(rand.NewSource(seed))
	m := make([][]int64, n)
	for i := range m {
		m[i] = make([]int64, n)
		for j := range m[i] {
			m[i][j] = int64(rng.Intn(1800))
		}
	}
	return m
}

func BenchmarkSolve(b *testing.B) {
	for _, n := range []int{50, 100, 200} {
		m := randomSquare(n, int64(n))
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				Solve(m)
			}
		})
	}
}
