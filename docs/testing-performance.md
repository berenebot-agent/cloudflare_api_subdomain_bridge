# Test-suite baseline and runner notes

Durable record for the test-suite performance work. Numbers are produced by
the commands below; re-run them to reproduce. Do not edit the historic rows —
append a new dated section instead.

## Environment (measured on)

| Property | Value |
| --- | --- |
| Host CPUs | 6 |
| Host RAM | 19 GB |
| `/tmp` | tmpfs (fsync ≈ 0.13 ms) |
| repo filesystem | ext4 (`/dev/sda2`, `discard`, fsync ≈ 18 ms for 100 KB) |
| Toolchain | `cloudflare-go:1.26` Docker image (`golang:1.26-bookworm` + `libsqlite3-dev`) |
| Go on host | none (expected) |
| Baseline commit | `408051c` (clean tree) |

## How the suite is invoked

Canonical commands (all run through `./cloudflare-go.sh`, or the new
`scripts/test.sh` runner which wraps the same container):

```bash
./cloudflare-go.sh test -count=1 ./...            # full offline suite
./cloudflare-go.sh test -race -count=1 ./...      # race gate
./cloudflare-go.sh test -run TestDNS ./cmd/bridge # one test / one group
./cloudflare-go.sh vet ./...
./cloudflare-go.sh gofmt -l .
bash tests/docker/smoke.sh                        # container smoke (Docker)
```

## Baseline — 2026-12-13, commit `408051c`

Wall-clock, warm module + build cache, `-count=1`:

| Tier | Command | Wall clock |
| --- | --- | --- |
| full suite | `go test -count=1 ./...` | **6.6 s** |
| full suite (`-p 1`) | `go test -count=1 -p 1 ./...` | 6.1 s |
| race gate | `go test -race -count=1 ./...` | **7.4 s** |
| one test | `go test -run TestAuthMinimumKeyLength ./cmd/bridge` | 0.15 s |
| test binary build (cached) | `go test -c ./cmd/bridge` | 1.0 s |

60 top-level tests, 81 including subtests, 0 skips.

### Per-test timing (top of the distribution)

| Test | Baseline |
| --- | --- |
| `TestMaintenanceInitialAndManualRefresh` | 1.10 s |
| `TestStorePutAllAtomic` | 0.42 s |
| `TestIdempotentDeletesAfterUpstream404` | 0.36 s |
| `TestDNSSameTypeRecordsAllowed` | 0.30 s |
| `TestAdminRefreshAndCleanupRetries` | 0.25 s |
| 40+ further tests | ≈ 0.08 s each (a flat floor) |

## Where the time actually goes (Phase 1)

Profiling the flat 0.08 s floor showed **no CPU samples at all** — the time is
waiting, not compute. Instrumenting `OpenStore` directly:

| Operation | overlay `/tmp` (t.TempDir) | disk-backed mount |
| --- | --- | --- |
| `OpenStore` on a **new** DB | **53–72 ms** | 1.1 ms |
| `OpenStore` on an **existing** DB | 0.5 ms | — |
| plain `create+write 100 KB+fsync` | 14–22 ms | 0.08 ms |
| plain `create+write 100 KB`, no fsync | 0.13 ms | 0.05 ms |

Buckets:

- **Fixed per-test fsync cost — dominant.** SQLite in WAL mode fsyncs on first
  schema creation. Nearly every test builds a fresh DB (`newServer`), so the
  suite pays ~60 ms × ~50 tests ≈ 3–4 s of pure fsync latency. `synchronous=OFF`
  removes it: the same suite drops to **1.9 s** with no test change.
- **Real compute / waiting in one test.** `TestMaintenanceInitialAndManualRefresh`
  (1.1 s) waits on the maintenance scheduler's 1 s ticker and polls every 10 ms.
  Its cost is genuine scheduler latency, not overhead.
- **Process/setup overhead.** Test binary build ~1 s (cached); container spawn
  ~0.15 s per invocation. Small by comparison.
- **Serial execution.** Tests already run one package; they are independent
  (each `newServer` gets its own `t.TempDir()` DB and its own `httptest`
  upstream on a dynamic port), so per-test parallelism is available but the
  suite is short enough that wall clock is dominated by the fsync floor, not
  by serialisation.

## After (see report section at the bottom of this file)

Measured 2026-12-13, same host and wrapper, warm caches, `-count=1`, 5 runs:

| Tier | Baseline | After | Factor |
| --- | --- | --- | --- |
| full suite (in-container `go test`) | 6.6 s | **1.1–1.2 s** | ≈ 5.7× |
| full suite (wall clock, `./cloudflare-go.sh`) | 9.3 s | **2.3 s** | ≈ 4.0× |
| race gate (in-container) | 7.4 s | **2.3 s** | ≈ 3.2× |
| one test (`-run TestAuthMinimumKeyLength`) | 0.15 s | 0.05 s | ≈ 3× |

The remainder of the wall clock is fixed container/build overhead (~1.1 s
per invocation) plus ~1.1 s of genuine test work; there is no fsync floor
left to remove.

---

# Test-suite optimisation report

## What changed

1. **Store gain — the dominant win.** `store.go` gained
   `OpenStoreWith(path, StoreOptions{UnsafeFastWrite: true})`, which adds
   `PRAGMA synchronous=OFF`. Every test builds a fresh database and each
   schema creation fsyncs; over the container's overlay filesystem that was a
   ~60 ms fsync per test. The test suite now opens its throwaway databases
   through a new `openTestStore` helper in `main_test.go`. **Production is
   untouched**: `main.go` still calls `OpenStore`, which keeps full durability.
   No test assertion changed — data is written and read back exactly as before,
   only the fsync is skipped (irrelevant for a `t.TempDir()` database that is
   thrown away).
2. **Deterministic scheduler test.** `TestMaintenanceInitialAndManualRefresh`
   used to wait a full 1 s ticker interval for its first refresh, because the
   test drained the scheduler's `wake` signal *before* starting
   `runMaintenance`. It now calls the real `queueRefresh()` (same wake signal
   production uses) before starting the scheduler, and polls until the state
   settles with a 5 s hang deadline instead of a fixed 100 × 10 ms loop. The
   behaviour under test (initial + manual refresh both query Cloudflare and
   settle to "Up to date") is asserted exactly as before; only the
   synchronisation changed from "wait for a tick" to "wake the scheduler".
3. **Runner (`scripts/test.sh`).** Wraps the same toolchain image as
   `./cloudflare-go.sh` and adds:
   - host-aware sizing — parallelism from detected CPUs, memory cap from half
     of detected RAM (floored 1 GiB, ceiling 8 GiB), all overridable
     (`BRIDGE_TEST_PARALLEL`, `BRIDGE_TEST_MEM`, `BRIDGE_TEST_GO`);
   - RAM-backed Go build cache on `/dev/shm` when it fits, with an explicit
     off switch (`BRIDGE_TEST_RAM_SCRATCH=0`);
   - two-tier logging — a one-line summary on stdout (with the first error
     inline on failure) and the full `go test -v` log on disk at
     `.test-artifacts/run-<stamp>.log`, always on, no flag;
   - run metadata header (commit, branch, clean/dirty, sizing) plus an
     append-only ledger (`.test-artifacts/ledger.tsv`) that survives log
     pruning (latest 10 logs kept);
   - a fast local loop: `scripts/test.sh -run TestDNS` runs one test/group.
4. `.gitignore` ignores `.test-artifacts/`.

## Before / after (canonical wrapper, warm cache)

| Tier | Baseline | After |
| --- | --- | --- |
| `./cloudflare-go.sh test -count=1 ./...` (in-container) | 6.6 s | 1.1–1.2 s |
| same, wall clock including container start | 9.3 s | 2.3 s |
| `./cloudflare-go.sh test -race -count=1 ./...` (in-container) | 7.4 s | 2.3 s |
| `TestMaintenanceInitialAndManualRefresh` | 1.10 s | ≈ 0.01 s |
| every other top-level test | ~0.08 s floor | ~0.01–0.06 s |

Test count and assertions are unchanged: 60 top-level tests, 81 including
subtests, **0 skips** — identical pass set before and after (`go test -v` diff:
81 `--- PASS` lines both sides). Five consecutive full runs all passed; the
race gate passed twice.

## What stayed serial, and why

- **Whole suite stays serial (no `t.Parallel`).** Measured: adding
  `t.Parallel()` to every test gave 2.47 s vs 2.30 s serial — no gain, and the
  race tier got *slower* (4.2 s vs 2.3 s). Once the fsync floor is gone the
  in-container work is ~1.1 s of process/startup cost that concurrency cannot
  shrink. Parallelism was tried, measured, and reverted rather than kept.
- **The timezone seam** (`configuredLocation`, an `atomic.Pointer` written by
  `loadAdmin` via `setTimezone`) is process-global. `TestAdminTimezoneSetting`
  asserts on it directly and ~11 admin tests write it through `loadAdmin`.
  Making the suite parallel would require either injecting the location into
  the `Server` (a product change) or serialising every admin test — both are
  worse than keeping the suite serial at 1.1 s. **Needs a human decision** only
  if the suite ever grows large enough to matter; it does not today.
- `TestStoreFilePermissions` and `TestLegacyLedgerIsPreserved` deliberately
  keep using the real `OpenStore`: they assert on file permissions and on a
  pre-existing on-disk ledger, so they must exercise the production open path.

## Deferred

- Sharding across workers: the suite is a single package, so `go test -p`
  shards nothing and there is only ~1 s of test work to split. Not worthwhile
  until a second package exists.
- Per-test parallelism: measured as a non-win (above); kept serial.

## Things to know

- CI (`.github/workflows/ci.yml`, `release.yml`) still invokes native
  `go test` and is unaffected by these changes; it still passes both the plain
  and race gates. `scripts/test.sh` is the local/container runner.
- `./cloudflare-go.sh build -o bridge ./cmd/bridge` reports
  `error obtaining VCS status` inside the container when the host git tree is
  owned by another UID; add `-buildvcs=false`. This predates this work and
  affects the clean tree equally.


---

# Layered-output runner — 2026-12-13 (commit after `b64c9d0`)

Implements the test-structure card. **No test was deleted, weakened or
skipped, and no assertion changed.** 81 original tests still pass; 3 tests were
added for the reporting helpers (84 total, 0 skips).

## Measurement on the native runner (warm module + build cache)

| Metric | Value |
| --- | --- |
| in-container `go test -count=1 ./...` (5 runs) | 1.107, 1.120, 1.129, 1.141, 1.156 s → **median 1.129 s** |
| `scripts/test.sh` wall clock (5 runs) | 2.20, 2.33, 2.38, 2.41, 2.45 s → **median 2.38 s** |
| runner `elapsed_ms` (in meta.txt) vs suite | 2385 ms wall; longest single test 90 ms |
| test binary build, warm cache | ~1.0 s (`go test -c`) |
| first-time cached image build | ~0 ms when `cloudflare-go:1.26` already exists |

**Build/cache time vs suite time.** The ~1.25 s difference between the runner
wall clock and `go test`'s own duration is fixed container overhead (`docker
run` start, bind mounts, tmpfs cache rsync), not suite work: the suite's own
reported duration is unchanged at **1.1–1.2 s** before and after this card.
There is no measurable regression from the runner, and no suite change here —
this card is structure only. `meta.txt` records `elapsed_ms` (whole run) and
`suite_ms` (longest test) so a later optimisation pass can separate the two.

Resource bounds: the container keeps its memory cap (`--memory`/`--memory-swap`,
half of host RAM, 1–8 GiB), gains an explicit `--cpus` limit equal to the
detected CPU count, and the whole execution step runs under a watchdog
(`BRIDGE_TEST_TIMEOUT`, default 900 s) so a hung suite cannot hang the caller.

## What changed

1. **`cmd/bridge/testreport_test.go`** — emits machine-readable records
   (`RUN`, `TESTMAIN`, `BEGIN`, `TEST`, `ASSERT`, `NOTE`, `CRASH`, `SUMMARY`)
   from a `TestMain` that otherwise hands straight to `testing.Main`. Records go
   to a file in the run folder (`BRIDGE_TEST_PROTOCOL=file`); the engine's own
   output is untouched, so `raw.log` stays a verbatim `go test -v` log.
   Inactive by default: an ordinary `go test` writes nothing.
2. **`begin(t)` / `b.end()` brackets** — every top-level test is bracketed.
   `TestSuiteFilesHaveBrackets` fails the build if a new test forgets.
3. **`scripts/test.sh`** — one runner: preserves the old argument contract
   (`-run X`, `-- <go test args>`, `-race`, no arguments → `./...`), adds
   `--exact`, `--last`, `--full <test>`, `--prune --keep N`, and a timeout.
4. **`scripts/test-format.py`** — the single reporting path: parses records and
   the raw log, attributes output to brackets, writes the layered files, and
   prints only the L1 summary.
5. **`scripts/test-runner-harness.sh` + fixtures** — offline design gate: 40
   assertions over a genuine captured run, a synthetic panic, a SIGKILL, a
   whole-file load failure, two genuine probe deaths, count drift, timeout, and
   the read-only flags. Only the execution step is swapped; formatting,
   attribution, flags and pruning run for real.
6. **Crash probes** (`cmd/bridge/testreport.probe_test.go`, `-tags crashprobe`)
   produce genuine mid-test deaths; excluded from the normal suite so they never
   appear as permanent skips.

## Crash attribution (what the report guarantees)

- An open `BEGIN` with no `TEST` record → **ERROR** for that test, with its
  source line. A killed process is never reported as a pass.
- A panic is attributed to the bracket that was open, and its first
  `*_test.go:line` frame becomes the L2 source line.
- A whole-file load failure is a standalone **CRASH** row, never folded into the
  preceding test.
- The runner's `SUMMARY` total is compared with the count the shell saw; a
  disagreement prints **COUNT MISMATCH** and marks the counts unreliable (a
  drifted report can never print `PASS`).

## Handoff for the speed pass

- Baseline to beat: **1.129 s** in-container suite, **2.38 s** runner wall.
- Where the remaining time is: ~1.1 s of real test work (dominated by the same
  per-test setup described above) plus ~1.25 s of fixed container overhead. The
  suite change from the previous pass (`synchronous=OFF`) is still in place.
- Read `meta.txt` (`elapsed_ms`, `suite_ms`) and `history.tsv` (per-run verdict
  and duration) rather than timing by hand.
- Do not change test semantics to win time; the layered report will show any
  test that starts passing without running.
