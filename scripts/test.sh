#!/usr/bin/env bash
# scripts/test.sh — the single entry point for the test suite.
#
# One invocation runs the suite, writes every detail into a per-run folder on
# disk, and prints only a short summary (L1) to stdout. The core rule:
#
#   NEVER RE-RUN TO SEE MORE — READ THE RUN FOLDER.
#
# Layout of the newest run (gitignored, `.test-artifacts/`):
#
#   latest/summary.txt        L1  counts, elapsed, first failures, run path
#   latest/failures.txt       L2  every failure/error with file:line
#   latest/detail/<suite>/<test>.log
#                             L3  one file per test that logged or failed
#   latest/raw.log            L3  the engine's complete unfiltered output
#   latest/meta.txt               run id, commit, branch, dirty state, sizing
#   latest/tests.txt              per-test status: STATUS<TAB>ms<TAB>test
#   latest/history.tsv            append-only ledger (shared, survives pruning)
#
# `latest` is a symlink to the newest run folder; runs are retained by default.
#
# Usage:
#   scripts/test.sh                       # full suite
#   scripts/test.sh -race                 # race gate (same suite, -race)
#   scripts/test.sh -run TestDNS          # regex filter, exactly as go test
#   scripts/test.sh --exact TestDNSIsolationAndMutations   # exact match
#   scripts/test.sh --last                # reprint the newest summary
#   scripts/test.sh --full <test>         # print one test's L3 log
#   scripts/test.sh --prune --keep 5      # delete all but the 5 newest runs
#
# Anything else is passed to `go test` verbatim (after `--` or bare flags), so
# the public invocation contract is unchanged: `scripts/test.sh -run X`,
# `scripts/test.sh -- -v ./cmd/bridge`, `scripts/test.sh -race` all still work.
#
# Everything is overridable:
#   BRIDGE_TEST_GO        toolchain image            (default cloudflare-go:1.26)
#   BRIDGE_TEST_MEM       container memory cap        (default: 50% of host RAM)
#   BRIDGE_TEST_PARALLEL  go test -p                  (default: detected CPUs)
#   BRIDGE_TEST_OUT       artifact directory          (default: .test-artifacts)
#   BRIDGE_TEST_TIMEOUT   whole-run timeout, seconds  (default: 900)
#   BRIDGE_TEST_KEEP      runs retained by default    (default: 10)
#   BRIDGE_TEST_RAM_SCRATCH  Go build cache on tmpfs (default: 1 if /dev/shm fits)
#   BRIDGE_TEST_RUNNER_EXEC  override the execution step (harness only)
#
# Exit status: 0 all tests passed, 1 failures/errors, 124 timeout, 2 usage.

set -euo pipefail

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
cd "$REPO_ROOT"

GO_IMAGE="${BRIDGE_TEST_GO:-cloudflare-go:1.26}"
CACHE_DIR="${CLOUDFLARE_GO_CACHE:-$HOME/.cache/cloudflare-go}"
MOD_CACHE="$CACHE_DIR/mod"
BUILD_CACHE="$CACHE_DIR/build"
OUT_DIR="${BRIDGE_TEST_OUT:-$REPO_ROOT/.test-artifacts}"
TIMEOUT_S="${BRIDGE_TEST_TIMEOUT:-900}"

mkdir -p "$MOD_CACHE" "$BUILD_CACHE" "$OUT_DIR"

# --- Command line -----------------------------------------------------------
MODE=run
RACE=0
KEEP="${BRIDGE_TEST_KEEP:-10}"
GO_ARGS=()
while [ $# -gt 0 ]; do
  case "$1" in
    -race) RACE=1; shift ;;
    --last) MODE=last; shift ;;
    --full) MODE=full; FULL_TEST="${2:-}"; shift 2 ;;
    --prune) MODE=prune; shift ;;
    --exact) EXACT="${2:-}"; shift 2 ;;
    --keep) KEEP="${2:-}"; shift 2 ;;
    --timeout) TIMEOUT_S="${2:-}"; shift 2 ;;
    -h|--help) sed -n '2,40p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    --) shift; GO_ARGS+=("$@"); break ;;
    *) GO_ARGS+=("$1"); shift ;;
  esac
done

# --exact is the exact-match form of the filter argument: `-run` takes a regex,
# so the plain name is anchored.
if [ -n "${EXACT:-}" ]; then
  GO_ARGS=(-run "^${EXACT}\$" ${GO_ARGS[@]+"${GO_ARGS[@]}"})
fi

# Keep the existing invocation contract: flags alone (e.g. `-run TestDNS`, or
# nothing at all) still run the whole suite, exactly as before. Arguments after
# `--` are passed to `go test` verbatim.
have_pkg=0
for a in ${GO_ARGS[@]+"${GO_ARGS[@]}"}; do
  case "$a" in ./*|*/...|*/*) have_pkg=1 ;; esac
done
if [ "${#GO_ARGS[@]}" -eq 0 ] || [ "$have_pkg" = 0 ]; then
  GO_ARGS=(${GO_ARGS[@]+"${GO_ARGS[@]}"} ./...)
fi

# --- Read-only modes: never run, never re-run -------------------------------
latest_dir() {
  [ -L "$OUT_DIR/latest" ] && readlink -f "$OUT_DIR/latest" || true
}

case "$MODE" in
  last)
    dir=$(latest_dir)
    [ -n "$dir" ] && [ -f "$dir/summary.txt" ] || { echo "test.sh: no runs yet in $OUT_DIR" >&2; exit 2; }
    cat "$dir/summary.txt"
    exit 0
    ;;
  full)
    dir=$(latest_dir)
    [ -n "$dir" ] || { echo "test.sh: no runs yet in $OUT_DIR" >&2; exit 2; }
    if [ -z "${FULL_TEST:-}" ]; then
      echo "test.sh: --full needs a test name (see $dir/failures.txt)" >&2; exit 2
    fi
    hit=$(find "$dir/detail" -name "$FULL_TEST.log" -print -quit 2>/dev/null || true)
    [ -n "$hit" ] || hit=$(grep -lr -F "$FULL_TEST" "$dir/detail" 2>/dev/null | head -1 || true)
    if [ -z "$hit" ]; then
      echo "test.sh: no detail log for '$FULL_TEST' in $dir/detail" >&2
      echo "test.sh: tests that logged nothing have no L3 file. raw.log has everything:" >&2
      echo "  grep -n '$FULL_TEST' $dir/raw.log" >&2
      exit 2
    fi
    cat "$hit"
    exit 0
    ;;
  prune)
    case "$KEEP" in ''|*[!0-9]*) echo "test.sh: --keep needs a number" >&2; exit 2 ;; esac
    mapfile -t all < <(ls -1dt "$OUT_DIR"/run-* 2>/dev/null || true)
    if [ "${#all[@]}" -le "$KEEP" ]; then
      echo "prune: ${#all[@]} run(s) kept, nothing to delete"
      exit 0
    fi
    for d in "${all[@]:$KEEP}"; do rm -rf "$d"; done
    echo "prune: deleted $((${#all[@]} - KEEP)) run(s), kept the newest $KEEP"
    exit 0
    ;;
esac

# --- Host-aware sizing: bound the resources, never hardcode ---------------
detect_cpus() {
  local n=""
  command -v nproc >/dev/null 2>&1 && n=$(nproc)
  if [ -z "$n" ] && command -v getconf >/dev/null 2>&1; then n=$(getconf _NPROCESSORS_ONLN 2>/dev/null || true); fi
  case "$n" in ''|*[!0-9]*) n=2 ;; esac
  [ "$n" -lt 1 ] && n=1
  printf '%s' "$n"
}
detect_mem_bytes() {
  local kb=""
  [ -r /proc/meminfo ] && kb=$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo)
  case "$kb" in ''|*[!0-9]*) printf '%s' 4294967296 ;; *) printf '%s' $((kb * 1024)) ;; esac
}

CPUS=$(detect_cpus)
PARALLEL="${BRIDGE_TEST_PARALLEL:-$CPUS}"
MEM_GB=$(( $(detect_mem_bytes) / 1024 / 1024 / 1024 ))
MEM_CAP_GB=$((MEM_GB / 2))
[ "$MEM_CAP_GB" -lt 1 ] && MEM_CAP_GB=1
[ "$MEM_CAP_GB" -gt 8 ] && MEM_CAP_GB=8
MEM_LIMIT="${BRIDGE_TEST_MEM:-${MEM_CAP_GB}g}"

# --- RAM-backed build cache when a tmpfs fits (keeps the suite off disk) --
RAM_SCRATCH="${BRIDGE_TEST_RAM_SCRATCH:-}"
if [ -z "$RAM_SCRATCH" ]; then
  RAM_SCRATCH=0
  if [ -d /dev/shm ]; then
    avail=$(df -k --output=avail /dev/shm 2>/dev/null | tail -1 | tr -d ' ')
    cachekb=$(du -sk "$BUILD_CACHE" 2>/dev/null | awk '{print $1}')
    case "$avail" in ''|*[!0-9]*) avail=0 ;; esac
    case "$cachekb" in ''|*[!0-9]*) cachekb=0 ;; esac
    [ "$avail" -gt $((cachekb * 2 + 262144)) ] && RAM_SCRATCH=1
  fi
fi
BUILD_MOUNT_SRC="$BUILD_CACHE"
if [ "$RAM_SCRATCH" = 1 ]; then
  RAM_BUILD=/dev/shm/cloudflare-go-build
  mkdir -p "$RAM_BUILD"
  rsync -a --delete "$BUILD_CACHE/" "$RAM_BUILD/" 2>/dev/null || cp -a "$BUILD_CACHE/." "$RAM_BUILD/" 2>/dev/null || true
  BUILD_MOUNT_SRC="$RAM_BUILD"
fi

# --- Build the cached toolchain image once, if missing --------------------
IMAGE_BUILD_MS=0
if ! docker image inspect "$GO_IMAGE" >/dev/null 2>&1; then
  echo "test.sh: building cached toolchain image $GO_IMAGE ..." >&2
  t0=$(date +%s%N)
  docker build -f "$REPO_ROOT/tests/docker/Dockerfile.gocache" \
    --build-arg "GO_BASE=golang:1.26-bookworm" \
    -t "$GO_IMAGE" "$REPO_ROOT/tests/docker" >&2
  IMAGE_BUILD_MS=$(( ($(date +%s%N) - t0) / 1000000 ))
fi

TTY_FLAG=""
[ -t 1 ] && TTY_FLAG="-it"

# --- Run metadata ----------------------------------------------------------
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
RUN_ID=$(date -u +%Y%m%d-%H%M%S)-$$
RUN_DIR="$OUT_DIR/run-$RUN_ID"
mkdir -p "$RUN_DIR/detail"
RAW="$RUN_DIR/raw.log"
RECORDS="$RUN_DIR/records.txt"
: >"$RECORDS"

SHA=$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)
BRANCH=$(git -C "$REPO_ROOT" rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)
if git -C "$REPO_ROOT" diff --quiet 2>/dev/null && git -C "$REPO_ROOT" diff --cached --quiet 2>/dev/null; then
  DIRTY=clean
else
  DIRTY=dirty
fi
TIER=$([ "$RACE" = 1 ] && echo race || echo test)
FILTER="${GO_ARGS[*]:-./...}"

# --- Execution step --------------------------------------------------------
# The only part the offline harness replaces: it writes a captured engine log
# to raw.log and its records to records.txt instead of running Go. Everything
# downstream is identical, which is what the harness verifies.
#
# Resource bounds: the container gets a memory cap and --cpus, and the whole
# step runs under `timeout` so a hung suite cannot hang the runner.
run_engine() {
  local flags=(-count=1 -v)
  [ "$RACE" = 1 ] && flags=(-race "${flags[@]}")
  # Records go to a file inside the run folder: docker does not forward the
  # host's extra fds into the container, so the sink has to live in a mount.
  # The engine's own output goes to raw.log untouched.
  docker run $TTY_FLAG --rm \
    --memory="$MEM_LIMIT" --memory-swap="$MEM_LIMIT" --cpus="$PARALLEL" \
    -e "GOFLAGS=-p=$PARALLEL" -e CGO_ENABLED=1 \
    -e BRIDGE_TEST_PROTOCOL=file -e BRIDGE_TEST_PROTOCOL_FILE=/records/records.txt \
    -v "$MOD_CACHE:/go/pkg/mod" \
    -v "$BUILD_MOUNT_SRC:/root/.cache/go-build" \
    -v "$REPO_ROOT:/src" -w /src \
    -v "$RUN_DIR:/records" \
    "$GO_IMAGE" \
    go test "${flags[@]}" "${GO_ARGS[@]}" >"$RAW" 2>&1
}

if [ -n "${BRIDGE_TEST_RUNNER_EXEC:-}" ]; then
  exec_step() { "$BRIDGE_TEST_RUNNER_EXEC" "$RAW" "$RECORDS"; }
else
  exec_step() { run_engine; }
fi

START=$(date +%s%N)
set +e
exec_step & STEP_PID=$!
WATCHDOG=""
# A watchdog that only fires on overrun. It is disowned and its own stdout and
# stderr are closed, so it can neither be waited on nor hold the caller's pipe
# open after the run finishes.
( sleep "$TIMEOUT_S"; kill -TERM "$STEP_PID" 2>/dev/null; sleep 5; kill -KILL "$STEP_PID" 2>/dev/null ) >/dev/null 2>&1 &
WATCHDOG=$!
disown "$WATCHDOG" 2>/dev/null || true
wait "$STEP_PID"; RC=$?
kill -TERM "$WATCHDOG" 2>/dev/null
set -e
ELAPSED_MS=$(( ($(date +%s%N) - START) / 1000000 ))
if [ "$RC" -gt 128 ] && [ "$ELAPSED_MS" -ge $((TIMEOUT_S * 1000)) ]; then
  RC=124
fi

[ -s "$RAW" ] || : >"$RAW"
[ "$RC" = 124 ] && echo "test.sh: TIMEOUT after ${TIMEOUT_S}s (set BRIDGE_TEST_TIMEOUT)" >>"$RAW"

# --- Format: the shell owns all parsing and formatting ---------------------
exec python3 "$SCRIPT_DIR/test-format.py" \
  --run-dir "$RUN_DIR" \
  --records "$RECORDS" \
  --raw "$RAW" \
  --rc "$RC" \
  --elapsed-ms "$ELAPSED_MS" \
  --tier "$TIER" \
  --sha "$SHA" \
  --branch "$BRANCH" \
  --tree "$DIRTY" \
  --filter "$FILTER" \
  --cpus "$CPUS" \
  --parallel "$PARALLEL" \
  --mem "$MEM_LIMIT" \
  --ram-scratch "$RAM_SCRATCH" \
  --stamp "$STAMP" \
  --image-build-ms "$IMAGE_BUILD_MS"
