#!/usr/bin/env bash
# scripts/test.sh — run the Go test suite through Docker with host-aware
# sizing, a two-tier log (summary on stdout, full detail on disk), run
# metadata, and an append-only ledger.
#
# The suite itself is hermetic (in-process SQLite in a per-test t.TempDir(),
# httptest upstreams on dynamic ports), so this wrapper adds no isolation of
# its own — it only makes a run reproducible, visible, and quick to invoke.
# Go is intentionally not installed on the host; every `go` command runs in
# the same cached toolchain image as ./cloudflare-go.sh.
#
# Usage:
#   scripts/test.sh                 # full offline suite
#   scripts/test.sh -race           # race gate
#   scripts/test.sh -run TestDNS    # fast local loop: one test / one group
#   scripts/test.sh -- -v ./cmd/bridge   # anything after -- goes to `go test`
#
# Everything is overridable:
#   BRIDGE_TEST_GO        toolchain image            (default cloudflare-go:1.26)
#   BRIDGE_TEST_MEM       container memory cap        (default: 50% of host RAM)
#   BRIDGE_TEST_PARALLEL  go test -p (build/test pkgs) (default: detected CPUs)
#   BRIDGE_TEST_OUT       artifact directory           (default: .test-artifacts)
#   BRIDGE_TEST_LEDGER    append-only run ledger       (default: .test-artifacts/ledger.tsv)
#   BRIDGE_TEST_VERBOSE   stream full `go test -v` to stdout   (default: 0)
#   BRIDGE_TEST_RAM_SCRATCH  mount the Go build cache on tmpfs (default: 1 if /dev/shm fits)
#   BRIDGE_TEST_RAM_SCRATCH=0  force it off

set -euo pipefail

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
cd "$REPO_ROOT"

GO_IMAGE="${BRIDGE_TEST_GO:-cloudflare-go:1.26}"
CACHE_DIR="${CLOUDFLARE_GO_CACHE:-$HOME/.cache/cloudflare-go}"
MOD_CACHE="$CACHE_DIR/mod"
BUILD_CACHE="$CACHE_DIR/build"
OUT_DIR="${BRIDGE_TEST_OUT:-$REPO_ROOT/.test-artifacts}"
LEDGER="${BRIDGE_TEST_LEDGER:-$OUT_DIR/ledger.tsv}"

mkdir -p "$MOD_CACHE" "$BUILD_CACHE" "$OUT_DIR"

# --- Split our flags from the `go test` arguments. --------------------------
# `-race` is a tier selector. Arguments after `--` are passed to `go test`
# verbatim; if the user gave only flags (e.g. `-run TestDNS`) with no package,
# default to ./... so the fast local loop does not fall back to the root dir.
RACE=0
if [ "${1:-}" = "-race" ]; then RACE=1; shift; fi
GO_ARGS=("$@")
if [ "${1:-}" = "--" ]; then GO_ARGS=("${@:2}"); fi
have_pkg=0
for a in "${GO_ARGS[@]}"; do
  case "$a" in ./*|*/...|*/*) have_pkg=1 ;; esac
done
if [ "${#GO_ARGS[@]}" -eq 0 ] || [ "$have_pkg" = 0 ]; then
  GO_ARGS=("${GO_ARGS[@]}" ./...)
fi

# --- Host-aware sizing (Phase 5). Never hardcode; always overridable. -----
detect_cpus() {
  local n=""
  if command -v nproc >/dev/null 2>&1; then n=$(nproc); fi
  if [ -z "$n" ] && command -v getconf >/dev/null 2>&1; then n=$(getconf _NPROCESSORS_ONLN 2>/dev/null || true); fi
  case "$n" in ''|*[!0-9]*) n=2 ;; esac   # conservative fallback
  [ "$n" -lt 1 ] && n=1
  printf '%s' "$n"
}
detect_mem_bytes() {
  local kb=""
  if [ -r /proc/meminfo ]; then
    kb=$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo)
  fi
  case "$kb" in ''|*[!0-9]*) printf '%s' 4294967296 ;; *) printf '%s' $((kb * 1024)) ;; esac
}

CPUS=$(detect_cpus)
PARALLEL="${BRIDGE_TEST_PARALLEL:-$CPUS}"
# Memory ceiling: half of physical RAM, floored at 1 GiB so a tiny CI box
# still fits the cgo toolchain, and never above 8 GiB.
MEM_BYTES=$(detect_mem_bytes)
MEM_GB=$((MEM_BYTES / 1024 / 1024 / 1024))
MEM_CAP_GB=$((MEM_GB / 2))
[ "$MEM_CAP_GB" -lt 1 ] && MEM_CAP_GB=1
[ "$MEM_CAP_GB" -gt 8 ] && MEM_CAP_GB=8
MEM_LIMIT="${BRIDGE_TEST_MEM:-${MEM_CAP_GB}g}"

# --- RAM-backed build cache when there is a tmpfs that fits (Phase 2). ----
RAM_SCRATCH="${BRIDGE_TEST_RAM_SCRATCH:-}"
if [ -z "$RAM_SCRATCH" ]; then
  RAM_SCRATCH=0
  if [ -d /dev/shm ]; then
    avail=$(df -k --output=avail /dev/shm 2>/dev/null | tail -1 | tr -d ' ')
    cachekb=$(du -sk "$BUILD_CACHE" 2>/dev/null | awk '{print $1}')
    case "$avail" in ''|*[!0-9]*) avail=0 ;; esac
    case "$cachekb" in ''|*[!0-9]*) cachekb=0 ;; esac
    # Only worthwhile if the tmpfs has room for a fresh copy with headroom.
    if [ "$avail" -gt $((cachekb * 2 + 262144)) ]; then RAM_SCRATCH=1; fi
  fi
fi

BUILD_MOUNT_SRC="$BUILD_CACHE"
RUNTIME_TMP=""
if [ "$RAM_SCRATCH" = 1 ]; then
  RAM_BUILD=/dev/shm/cloudflare-go-build
  if command -v rsync >/dev/null 2>&1; then
    mkdir -p "$RAM_BUILD"
    rsync -a --delete "$BUILD_CACHE/" "$RAM_BUILD/" 2>/dev/null || cp -a "$BUILD_CACHE/." "$RAM_BUILD/" 2>/dev/null || true
  else
    mkdir -p "$RAM_BUILD"
    cp -a "$BUILD_CACHE/." "$RAM_BUILD/" 2>/dev/null || true
  fi
  BUILD_MOUNT_SRC="$RAM_BUILD"
fi

# --- Build the cached toolchain image once, if missing. -------------------
if ! docker image inspect "$GO_IMAGE" >/dev/null 2>&1; then
  echo "test.sh: building cached toolchain image $GO_IMAGE ..." >&2
  docker build -f "$REPO_ROOT/tests/docker/Dockerfile.gocache" \
    --build-arg "GO_BASE=golang:1.26-bookworm" \
    -t "$GO_IMAGE" "$REPO_ROOT/tests/docker" >&2
fi

TTY_FLAG=""
if [ -t 1 ]; then TTY_FLAG="-it"; fi

# --- Run metadata (Phase 6). ----------------------------------------------
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
SAFE_STAMP=$(date -u +%Y%m%d-%H%M%S)
RUN_LOG="$OUT_DIR/run-$SAFE_STAMP.log"
SHA=$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)
BRANCH=$(git -C "$REPO_ROOT" rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)
if git -C "$REPO_ROOT" diff --quiet 2>/dev/null && git -C "$REPO_ROOT" diff --cached --quiet 2>/dev/null; then
  DIRTY=clean
else
  DIRTY=dirty
fi
TIER=$([ "$RACE" = 1 ] && echo race || echo test)

GO_TEST_FLAGS=(-count=1 -p "$PARALLEL")
[ "$RACE" = 1 ] && GO_TEST_FLAGS=(-race "${GO_TEST_FLAGS[@]}")
# Full detail is always on disk; stdout gets a summary unless asked otherwise.
VERBOSE=0; [ "${BRIDGE_TEST_VERBOSE:-0}" = 1 ] && VERBOSE=1

{
  echo "# run $STAMP"
  echo "# tier=$TIER sha=$SHA branch=$BRANCH tree=$DIRTY"
  echo "# cpus=$CPUS parallel=$PARALLEL mem_cap=$MEM_LIMIT ram_scratch=$RAM_SCRATCH"
  echo "# go_args=${GO_ARGS[*]}"
  echo "# ---------- full log follows ----------"
} >"$RUN_LOG"

START=$(date +%s%N)
set +e
docker run $TTY_FLAG --rm \
  --memory="$MEM_LIMIT" --memory-swap="$MEM_LIMIT" \
  -e "GOFLAGS=-p=$PARALLEL" -e CGO_ENABLED=1 \
  -v "$MOD_CACHE:/go/pkg/mod" \
  -v "$BUILD_MOUNT_SRC:/root/.cache/go-build" \
  -v "$REPO_ROOT:/src" -w /src \
  "$GO_IMAGE" \
  go test "${GO_TEST_FLAGS[@]}" -v "${GO_ARGS[@]}" 2>&1 | tee -a "$RUN_LOG" | { if [ "$VERBOSE" = 1 ]; then cat; else grep -E '^(ok|FAIL|--- FAIL|panic:|=== RUN [^/]+$)' ; fi; } >>"$RUN_LOG"
RC=${PIPESTATUS[0]}
set -e
END=$(date +%s%N)
ELAPSED_MS=$(( (END - START) / 1000000 ))

# --- Summary to stdout (first error inline on failure). -------------------
FIRST_FAIL=$(grep -m1 -E '^\s+--- FAIL:|^\s*--- FAIL:|panic:' "$RUN_LOG" || true)
if [ "$RC" -eq 0 ]; then
  echo "PASS  tier=$TIER  ${ELAPSED_MS}ms  detail: $RUN_LOG"
else
  echo "FAIL  tier=$TIER  ${ELAPSED_MS}ms  detail: $RUN_LOG" >&2
  [ -n "$FIRST_FAIL" ] && echo "first error: $FIRST_FAIL" >&2
fi

# --- Append-only ledger (survives log pruning). ---------------------------
if [ ! -f "$LEDGER" ]; then
  printf 'timestamp\tsha\tbranch\ttree\ttier\tresult\tms\tcpus\tparallel\tmem_cap\tram_scratch\tlog\n' >"$LEDGER"
fi
RESULT=$([ "$RC" -eq 0 ] && echo pass || echo fail)
printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
  "$STAMP" "$SHA" "$BRANCH" "$DIRTY" "$TIER" "$RESULT" "$ELAPSED_MS" \
  "$CPUS" "$PARALLEL" "$MEM_LIMIT" "$RAM_SCRATCH" "$(basename "$RUN_LOG")" >>"$LEDGER"

# --- Keep latest detail; prune old logs but never the ledger. -------------
KEEP="${BRIDGE_TEST_KEEP:-10}"
ls -1t "$OUT_DIR"/run-*.log 2>/dev/null | tail -n +"$((KEEP + 1))" | xargs -r rm -f

exit "$RC"
