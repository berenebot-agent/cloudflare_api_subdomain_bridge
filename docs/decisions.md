# Decision log

Short records of choices that shape the repository, with the reason and what
would make us revisit them. Newest first; append, do not rewrite history.

| # | Date | Decision | Why | Revisit if |
| --- | --- | --- | --- | --- |
| D1 | 2026-12-13 | The test runner's output is layered on disk (`summary` → `failures` → per-test detail → raw log) and stdout carries only the summary. | A failing suite used to mean scrolling a wall of output or re-running with different flags. Reading a file is cheaper than a re-run, and a re-run can hide a flaky or a once-only failure. | Nobody opens the run folder, or runs get so large that per-test files dominate. |
| D2 | 2026-12-13 | The test binary emits its own machine-readable records (`BEGIN`/`TEST`/`ASSERT`/`NOTE`/`CRASH`/`SUMMARY`) instead of the shell parsing `go test` output. | `go test`'s text format is for humans and changes; a test that dies prints no result at all, and a panic's frame does not say which bracket was open. Owning the records makes crash attribution explicit and parser drift detectable. | The records ever disagree with `go test` in a way `TestSuiteFilesHaveBrackets` cannot catch. |
| D3 | 2026-12-13 | An open bracket with no `TEST` record is reported as `ERROR`, never as a pass. | A process that is killed mid-test prints nothing for that test. `go test` exits non-zero, but the layered report must also name *which* test died and where, or a crash looks like a pass with a missing row. | — |
| D4 | 2026-12-13 | Records go out through a file in the run folder (bind-mounted), not a forwarded fd. | `docker run` does not forward the host's extra file descriptors into the container, so an fd-based sink silently loses every record while the suite passes. The mount is the only reliable channel across the Docker boundary. | The runner stops using Docker. |
| D5 | 2026-12-13 | `go test` itself is left untouched in CI. | CI logs stay verbatim and comparable across commits; the runner is a local/agent convenience layered *around* the suite, not a replacement for it. | CI needs the layered report, e.g. for a flaky-test dashboard. |
| D6 | 2026-12-13 | Crash probes are compiled only with `-tags crashprobe`. | They exist to produce real mid-test deaths for the harness. Left in the normal build they appear as permanent skips, which trains readers to ignore skips. | — |

## How to read a failed run

1. `scripts/test.sh --last` or read `.test-artifacts/latest/summary.txt` (L1).
2. Read `failures.txt` (L2) for the source line of every failure.
3. Open `detail/<suite>/<test>.log` (L3) only for the test you are fixing.
4. `raw.log` is the unfiltered engine log, for anything the layers do not
   explain (ordering, timing, goroutine dumps).

Never re-run to "see more": everything is already on disk. Re-run only to check
whether a fix worked.
