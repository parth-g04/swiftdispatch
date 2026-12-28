# The Hungarian algorithm, by hand

The *assignment problem*: given a cost matrix `C[driver][order]` (pickup ETA in seconds), choose at most one order per driver and one driver per order, matching as many as possible, so that the total cost is minimal.

## Why greedy is not enough

Two drivers and two orders. Order A arrived first.

| | Order A | Order B |
|---|---|---|
| Driver 1 | 60 s | 70 s |
| Driver 2 | 65 s | 600 s |

- **Greedy (FIFO, nearest):** A takes its nearest driver, D1 (60 s). B is left with D2 (600 s). Total **660 s**.
- **Optimal:** A → D2 (65 s), B → D1 (70 s). Total **135 s**.

Giving each order its locally best driver can be terrible globally. This exact case is `TestGreedyPitfallHungarianWins` in `internal/dispatch`.

## Worked 3×3 example

Rows are drivers, columns are orders (this matrix is `TestHandExample` in `internal/assignment`):

```
        o0  o1  o2
d0   [   4,  1,  3 ]
d1   [   2,  0,  5 ]
d2   [   3,  2,  2 ]
```

**Step 1: row reduction.** Subtract each row's minimum (1, 0, 2). Every row now has a zero.

```
[ 3, 0, 1 ]
[ 2, 0, 5 ]
[ 1, 0, 0 ]
```

**Step 2: column reduction.** Subtract each column's minimum (1, 0, 0).

```
[ 2, 0, 1 ]
[ 1, 0, 5 ]
[ 0, 0, 0 ]
```

Subtracting a constant from a whole row or column changes every complete assignment's total by the same amount, so the optimal assignment does not change.

**Step 3: cover all zeros with as few lines as possible.** Column o1 and row d2 cover every zero: 2 lines. We need 3 (one per row) before an assignment made only of zeros exists.

**Step 4: create a new zero.** The smallest uncovered value is 1 (at d1,o0). Subtract it from every uncovered cell and add it to every cell covered twice (d2,o1):

```
[ 1, 0, 0 ]
[ 0, 0, 4 ]
[ 0, 1, 0 ]
```

**Step 5: repeat step 3.** Now three lines are needed, so a full assignment of zeros exists: d0→o1, d1→o0, d2→o2. In the original matrix that costs 1 + 2 + 2 = **5**, the minimum.

## How the code does the same thing (O(n³))

`internal/assignment/hungarian.go` uses the equivalent "potentials" formulation:

- Each row gets a number `u[r]` and each column a number `v[c]`, with `u[r] + v[c] ≤ C[r][c]` always. These are exactly the amounts subtracted in steps 1, 2 and 4.
- A cell with `u[r] + v[c] = C[r][c]` is *tight*: it is a zero of the reduced matrix.
- Rows are added one at a time. For a new row, a Dijkstra-like search grows alternating paths over tight cells (`minv`, `way`). When it gets stuck, the potentials move by the smallest slack `delta` (step 4), which creates a new tight cell without breaking existing ones.
- When the search reaches a free column, the path is flipped and the matching grows by one.

Each row costs O(n²), so the whole run is O(n³). Measured: n = 50 → 0.1 ms, n = 100 → 0.6 ms, n = 200 → 2.4 ms (see `docs/RESULTS.md`).

## Rectangular batches and forbidden pairs

- A batch usually has more drivers than orders (or the reverse). The matrix is padded to n×n with cost-0 dummy cells, and a row matched to a dummy column stays unassigned.
- A driver that is not a candidate for an order (too far, wrong vehicle, declined earlier), or whose ETA exceeds 15 minutes, gets cost `BigM = 10¹²`. Any pair the solver returns with cost ≥ BigM is discarded.

## Keeping n small

- Dispatch runs per H3 res-6 zone (about 36 km²), not over the whole city.
- Each order keeps only its 10 nearest candidates (k-ring search on res-8 cells).
- Batches form every `batch_window_ms` (2 s by default). In the experiments the average batch held 2–8 orders and the slowest solve took about 3 ms.
