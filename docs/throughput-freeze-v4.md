# Throughput under the freeze guard: measured, and still not claimable

Amara asked at the end of Stream A for a controlled re-measure at probe, declining to claim
either a write regression or its absence because her three paired runs were inside the noise.
This is that re-measure. **Her refusal stands: four runs cannot separate the effect from the
variance, and the shape of the variance is itself the interesting part.**

The change under test: `freezeGuard` adds one status read per leg inside the write lock
(`core/store.go`), plus migration 0005's partial index on `status`.

## What was run

`go test ./tests/ -run TestR19_ThroughputBaseline -count=1`, alternating between a clone
checked out at the burst base `dbc1e3e68` (PRE) and the integrated tree (POST), on the same
machine in the same window, second pair in reversed order to control for drift.

A first reading was discarded before it was believed: the figure produced by the full-suite
run (`write|1` at 65 ops/s, a 51x apparent collapse) was taken while the machine was at load
average 9.9 with another full test suite and several agents running. A 51x drop is not one
status read per leg. Machine state is the first thing to check, not the last.

## Write throughput, ops/sec

| concurrency | PRE #1 | POST #1 | PRE #2 | POST #2 |
|---|---|---|---|---|
| 1 | 2429 | **2837** | 2448 | **1547** |
| 8 | 1187 | **1952** | 1305 | **1111** |
| 64 | 1062 | **1348** | 1163 | **935** |

Pair 1 says POST is faster at every concurrency. Pair 2 says POST is slower at every
concurrency. **The direction reverses between pairs**, which is the definition of a result
inside the noise.

Reads were flat throughout (393/247/249 PRE against 393/217/248 POST in pair 1), consistent
with the guard touching no read path — which is what the design claims.

`failed_invariants` is 0 in every row of every run. Whatever the throughput question turns
out to be, correctness held.

## The observation worth carrying

PRE is stable across its two runs (2429/2448, 1187/1305, 1062/1163). POST is not
(2837/1547, 1952/1111, 1348/935). The spread on the changed code is several times the spread
on the base.

That asymmetry is a hypothesis, not a finding: an extra read inside the write lock would
plausibly make throughput more sensitive to whatever else the machine is doing, which is
exactly what higher variance under identical conditions looks like. Two pairs cannot
establish it, and this document does not claim it.

**What would settle it:** repeated paired runs on an otherwise idle machine, reporting the
distribution rather than a median — enough runs that the variance itself is the measurement.
Until then the honest statement is the one Amara made first: no regression is separable from
the noise, and neither is its absence.
