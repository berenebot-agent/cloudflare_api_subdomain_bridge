#!/usr/bin/env bash
# scripts/test-runner-harness.sh — offline verification of the test runner.
#
# Design gate for scripts/test.sh. It copies nothing from the suite's behaviour:
# it runs the *real* runner (scripts/test.sh) against a *synthetic* execution
# step (BRIDGE_TEST_RUNNER_EXEC copies a fixture into raw.log and its records
# into records.txt), then asserts on the run folder the runner produced. Only
# the execution step is replaced — discovery, attribution, formatting, flags,
# pruning and the ledger all run for real.
#
# Fixtures (scripts/test-harness/fixtures/<case>/):
#   clean            one genuinely captured log from the real suite
#   crash-goroutine  panic inside a test: BEGIN with no TEST + a frame in-file
#   runner-death     SIGKILL inside a test: BEGIN with no TEST, no stack trace
#   load-failure     a whole file failed to build: standalone CRASH
#   real-*           genuine deaths from the crash probes (-tags crashprobe),
#                    captured once so the shape is a real engine's, not ours
#
# Two further cases are generated here because they cannot be fixtures:
#   timeout          the execution step sleeps past --timeout
#   drift            a SUMMARY that disagrees with the record count
#
# Usage: scripts/test-runner-harness.sh   (exit 0 = all expectations held)
set -euo pipefail

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
FIXTURES="$REPO_ROOT/scripts/test-harness/fixtures"
WORK=$(mktemp -d)
OUT="$WORK/artifacts"
PASSES=0
FAILS=0

cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

ok() { PASSES=$((PASSES + 1)); printf '  ok   %s\n' "$*"; }
bad() { FAILS=$((FAILS + 1)); printf '  FAIL %s\n' "$*" >&2; }
check() { # check <description> <command...>
  local desc=$1; shift
  if "$@" >/dev/null 2>&1; then ok "$desc"; else bad "$desc"; fi
}
contains() { # contains <file> <literal>
  grep -qF -- "$2" "$1"
}
not_contains() {
  ! grep -qF -- "$2" "$1"
}

# The harness exec step: copy the named fixture pair into the run folder.
STEP="$WORK/step.sh"
cat >"$STEP" <<'STEP_EOF'
#!/usr/bin/env bash
set -euo pipefail
raw=$1; records=$2
cp "$FIXTURE/raw.log" "$raw"
: >"$records"
[ -f "$FIXTURE/records.txt" ] && cp "$FIXTURE/records.txt" "$records"
exit 0
STEP_EOF
chmod +x "$STEP"

run_case() { # run_case <fixture-dir> [extra flags...]
  local fixture=$1; shift
  BRIDGE_TEST_RUNNER_EXEC="$STEP" FIXTURE="$fixture" \
    BRIDGE_TEST_OUT="$OUT" BRIDGE_TEST_TIMEOUT=60 \
    "$SCRIPT_DIR/test.sh" "$@" >"$WORK/stdout.txt" 2>"$WORK/stderr.txt" || true
}

status_of() { awk -F'\t' -v n="$2" '$3 == n {print $1}' "$1/tests.txt"; }

# --- 1. clean run ----------------------------------------------------------
echo "fixture: clean"
run_case "$FIXTURES/clean"
D="$OUT/latest"
check "summary.txt is the L1 output" test -s "$D/summary.txt"
check "stdout is the same summary" cmp -s "$D/summary.txt" "$WORK/stdout.txt"
check "summary reports PASS" contains "$D/summary.txt" "PASS"
check "raw.log is copied verbatim" cmp -s "$D/raw.log" "$FIXTURES/clean/raw.log"
check "failures.txt says no failures" contains "$D/failures.txt" "no failures"
check "meta.txt records the sha" grep -q '^sha: ' "$D/meta.txt"
check "meta.txt records the verdict" contains "$D/meta.txt" "verdict: PASS"
check "tests.txt has a PASS row" test "$(status_of "$D" TestAuthMinimumKeyLength)" = PASS
check "history.tsv exists at the artifacts root" test -s "$OUT/history.tsv"
check "latest is a symlink to the newest run" test -L "$OUT/latest"
check "no COUNT MISMATCH on a clean run" not_contains "$D/summary.txt" "COUNT MISMATCH"

# --- 2. a goroutine dies mid-test -----------------------------------------
echo "fixture: crash-goroutine"
run_case "$FIXTURES/crash-goroutine"
D="$OUT/latest"
check "the bracketed test is ERROR, never PASS" test "$(status_of "$D" TestStorePutAllAtomic)" = ERROR
check "the completed test stays PASS" test "$(status_of "$D" TestAuthMinimumKeyLength)" = PASS
check "summary says FAIL" contains "$D/summary.txt" "FAIL"
check "failures.txt names the dead test" contains "$D/failures.txt" "ERROR TestStorePutAllAtomic"
check "failures.txt gives its source line" contains "$D/failures.txt" "main_test.go:161"
check "failures.txt quotes the engine frame" contains "$D/failures.txt" "panic:"

# --- 3. the process is killed mid-test ------------------------------------
echo "fixture: runner-death"
run_case "$FIXTURES/runner-death"
D="$OUT/latest"
check "a killed test is ERROR" test "$(status_of "$D" TestAdminTimezoneSetting)" = ERROR
check "no summary claim of a pass" not_contains "$D/summary.txt" " 0 error"
check "the missing TEST record is explained" contains "$D/failures.txt" "no TEST record"

# --- 4. a whole file fails to load ----------------------------------------
echo "fixture: load-failure"
run_case "$FIXTURES/load-failure"
D="$OUT/latest"
check "the preceding test is untouched" test "$(status_of "$D" TestAuthMinimumKeyLength)" = PASS
check "a standalone CRASH row exists" contains "$D/tests.txt" "CRASH"
check "the crash is not folded into the previous test" contains "$D/failures.txt" "LOAD FAILURE"
check "the crash keeps the package name" contains "$D/failures.txt" "cloudflare-subdomain-bridge/cmd/bridge"

# --- 4b. genuine deaths captured from the real engine ---------------------
echo "fixture: real-goroutine-crash (panic inside a test)"
run_case "$FIXTURES/real-goroutine-crash"
D="$OUT/latest"
check "attributed to the probe test, never PASS" test "$(status_of "$D" TestCrashGoroutine)" = ERROR
check "keeps the probe's file in the failure" contains "$D/failures.txt" "testreport.probe_test.go"
check "no spurious COUNT MISMATCH for a dead process" not_contains "$D/summary.txt" "COUNT MISMATCH"

echo "fixture: real-process-death (SIGKILL inside a test)"
run_case "$FIXTURES/real-process-death"
D="$OUT/latest"
check "attributed to the killed test, never PASS" test "$(status_of "$D" TestCrashOS)" = ERROR
check "the kill is visible in the log" contains "$D/raw.log" "signal: killed"

# --- 5. count drift is reported, never silently passed --------------------
echo "case: drift"
DRIFT="$WORK/drift"
mkdir -p "$DRIFT"
cp "$FIXTURES/clean/raw.log" "$DRIFT/raw.log"
sed -E 's/^SUMMARY ([0-9]+) ([0-9]+) ([0-9]+)$/SUMMARY \1 99 \3/' "$FIXTURES/clean/records.txt" >"$DRIFT/records.txt"
run_case "$DRIFT"
D="$OUT/latest"
check "COUNT MISMATCH is printed" contains "$D/summary.txt" "COUNT MISMATCH"
check "counts are marked unreliable" contains "$D/summary.txt" "unreliable"
check "a drifted parse is never PASS" test "$(grep -c '^PASS  ' "$D/summary.txt" || true)" = 0

# --- 6. the timeout bounds execution --------------------------------------
echo "case: timeout"
SLOW="$WORK/slow.sh"
printf '#!/usr/bin/env bash\nsleep 30\n' >"$SLOW"
chmod +x "$SLOW"
sleep 3 & SPID=$!
start=$(date +%s)
set +e
BRIDGE_TEST_RUNNER_EXEC="$SLOW" BRIDGE_TEST_OUT="$OUT" BRIDGE_TEST_TIMEOUT=2 \
  "$SCRIPT_DIR/test.sh" >"$WORK/timeout.txt" 2>&1
kill "$SPID" 2>/dev/null
set -e
elapsed=$(( $(date +%s) - start ))
check "the run is cut off near the budget (${elapsed}s)" test "$elapsed" -lt 20
check "the timeout is reported" grep -q "TIMEOUT" "$OUT/latest/summary.txt"

# --- 7. read-only flags never re-run --------------------------------------
echo "case: flags"
before=$(ls -1d "$OUT"/run-* | wc -l)
BRIDGE_TEST_OUT="$OUT" "$SCRIPT_DIR/test.sh" --last >"$WORK/last.txt" 2>/dev/null
check "--last reprints the newest summary" cmp -s "$WORK/last.txt" "$OUT/latest/summary.txt"
test "$(ls -1d "$OUT"/run-* | wc -l)" = "$before" && ok "--last did not create a run" || bad "--last created a run"

run_case "$FIXTURES/clean"
BRIDGE_TEST_OUT="$OUT" "$SCRIPT_DIR/test.sh" --full TestAuthMinimumKeyLength >"$WORK/full.txt" 2>/dev/null || true
check "--full prints a test's detail log" contains "$WORK/full.txt" "# TestAuthMinimumKeyLength"

run_case "$FIXTURES/clean" --keep 2 >/dev/null
total=$(ls -1d "$OUT"/run-* | wc -l)
BRIDGE_TEST_OUT="$OUT" "$SCRIPT_DIR/test.sh" --prune --keep 2 >"$WORK/prune.txt" 2>/dev/null
check "--prune keeps --keep runs" test "$(ls -1d "$OUT"/run-* | wc -l)" -le 2
check "the ledger survives pruning" test -s "$OUT/history.tsv"
check "the ledger grew past the retained runs" test "$(wc -l <"$OUT/history.tsv")" -gt 3

# --- report ---------------------------------------------------------------
echo
echo "harness: $PASSES passed, $FAILS failed"
[ "$FAILS" -eq 0 ]
