// Package assignment solves the linear assignment problem with the
// Hungarian algorithm (Kuhn–Munkres, O(n³) "potentials" formulation),
// written from scratch as required by AGENTS.md rule 5.
//
// # The problem
//
// We have R drivers (rows) and C orders (columns) and a cost matrix
// cost[r][c] = pickup ETA in seconds if driver r serves order c. We want to
// pick pairs so that every order gets at most one driver, every driver gets at
// most one order, as many pairs as possible are made, and the total cost is
// minimal.
//
// # The idea in one paragraph
//
// Give every row a number u[r] and every column a number v[c] (the
// "potentials") such that u[r] + v[c] <= cost[r][c] for every cell. An edge
// with u[r] + v[c] == cost[r][c] is called "tight". Any perfect matching that
// uses only tight edges is optimal, because its cost equals sum(u)+sum(v),
// which is a lower bound for every matching. The algorithm adds rows one at a
// time. For a new row it grows a tree of alternating paths using only tight
// edges (a Dijkstra-like search over columns). If it reaches a free column it
// flips the path (augmenting the matching by one). If it gets stuck, it
// changes the potentials by the smallest slack "delta" so that at least one
// new edge becomes tight, without breaking any existing tight edge. Each row
// costs O(n²), so the whole run is O(n³).
//
// # Rectangular matrices and forbidden pairs
//
// The matrix is padded to n×n with n = max(R, C) using cost 0 dummy cells: a
// driver matched to a dummy order (or an order matched to a dummy driver)
// simply stays unassigned. Pairs that are not allowed (driver is not a
// candidate for the order) should be given cost BigM; callers discard any
// returned pair whose cost is >= BigM. Because BigM is larger than any sum of
// real costs, the optimum never uses a BigM cell when a real alternative
// exists.
package assignment

import "fmt"

// BigM is the cost used for forbidden pairs. It is large enough that
// 200 rows × max realistic ETA (1e6 s) is still far below it, and small
// enough that n·BigM fits easily into int64.
const BigM int64 = 1_000_000_000_000

const inf int64 = 1 << 62

// Solve returns assign where assign[r] is the column given to row r, or -1
// if the row is left unassigned (only possible when rows > cols). The matrix
// must be rectangular (all rows equal length). Costs may be negative.
func Solve(cost [][]int64) []int {
	rows := len(cost)
	if rows == 0 {
		return nil
	}
	cols := len(cost[0])
	for r := range cost {
		if len(cost[r]) != cols {
			panic(fmt.Sprintf("assignment: row %d has %d columns, want %d", r, len(cost[r]), cols))
		}
	}
	assign := make([]int, rows)
	for r := range assign {
		assign[r] = -1
	}
	if cols == 0 {
		return assign
	}

	n := max(rows, cols)
	// a(i, j) is the padded, 1-indexed cost matrix. Index 0 is a sentinel
	// "virtual" column used as the root of the search tree.
	a := func(i, j int) int64 {
		if i <= rows && j <= cols {
			return cost[i-1][j-1]
		}
		return 0 // dummy row or dummy column
	}

	u := make([]int64, n+1)    // row potentials
	v := make([]int64, n+1)    // column potentials
	p := make([]int, n+1)      // p[j] = row currently matched to column j (0 = free)
	way := make([]int, n+1)    // way[j] = previous column on the alternating path to j
	minv := make([]int64, n+1) // minv[j] = smallest slack seen so far for column j
	used := make([]bool, n+1)  // used[j] = column j is already in the search tree

	for i := 1; i <= n; i++ {
		// Start a search from the new row i, attached to virtual column 0.
		p[0] = i
		j0 := 0
		for j := 0; j <= n; j++ {
			minv[j] = inf
			used[j] = false
		}
		for {
			used[j0] = true
			i0 := p[j0] // the row we just reached through column j0
			delta := inf
			j1 := 0
			// Relax every column not yet in the tree from row i0 and find the
			// column with the smallest slack.
			for j := 1; j <= n; j++ {
				if used[j] {
					continue
				}
				slack := a(i0, j) - u[i0] - v[j]
				if slack < minv[j] {
					minv[j] = slack
					way[j] = j0
				}
				if minv[j] < delta {
					delta = minv[j]
					j1 = j
				}
			}
			// Shift potentials by delta: tree rows go up, tree columns go
			// down (tight edges stay tight), other columns' slacks shrink.
			for j := 0; j <= n; j++ {
				if used[j] {
					u[p[j]] += delta
					v[j] -= delta
				} else {
					minv[j] -= delta
				}
			}
			j0 = j1
			if p[j0] == 0 {
				break // reached a free column: we can augment
			}
		}
		// Flip the alternating path back to the root, augmenting the
		// matching by one edge.
		for {
			j1 := way[j0]
			p[j0] = p[j1]
			j0 = j1
			if j0 == 0 {
				break
			}
		}
	}

	for j := 1; j <= n; j++ {
		if r := p[j]; r != 0 && r <= rows && j <= cols {
			assign[r-1] = j - 1
		}
	}
	return assign
}

// TotalCost sums cost over the assigned pairs.
func TotalCost(cost [][]int64, assign []int) int64 {
	var total int64
	for r, c := range assign {
		if c >= 0 {
			total += cost[r][c]
		}
	}
	return total
}
