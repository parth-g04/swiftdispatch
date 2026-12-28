# SwiftDispatch local verification

13 Go packages with tests passed without cgo. In the 25-minute simulation with seed 42, Hungarian matching achieved 44.05% within 60 seconds versus 37.04% for greedy ETA. Average pickup ETA was 166.33 versus 149.25 seconds. The hexgrid option now runs without compiling H3. Local H3 validation was blocked by a 32-bit C compiler.

A simulated fleet cannot predict live traffic or driver acceptance.

## Reproduce the main check

Run from the repository root after setup.

~~~sh
CGO_ENABLED=0 go run ./cmd/sim -index hexgrid -scenario scenarios/normal_day.yaml -strategy all -drivers 400 -duration 25 -out out
~~~

Other benchmark tables describe separate experiments or planned measurements.
