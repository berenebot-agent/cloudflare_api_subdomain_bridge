# Contributing to Cloudflare Subdomain Bridge

Thanks for helping improve the bridge. It is a pre-1.0 (`0.x`), single-service
Docker Compose project: one process, one container, one Cloudflare
account/zone, one SQLite file. Small, focused changes are easiest to review.

Please read [`SECURITY.md`](SECURITY.md) before reporting a suspected
vulnerability, and never open a public issue for one.

## Before opening a change

1. Check existing issues and the docs in this repository first. Describe the
   user-visible behaviour, the security impact, and the compatibility
   implications directly in the change description.
2. **Never include credentials in a commit, test, log or example.** That means
   client bearer keys, the upstream `CF_API_TOKEN`, tunnel connector tokens,
   the administrator password, session cookie values, and real Cloudflare
   response bodies from a live zone. Startup rejects placeholder-looking
   passwords, so do not "fix" a failing test by weakening that check.
3. Permission-boundary changes get extra scrutiny. The subdomain scope check,
   the drift `409`s and the ownership ledger are the product, not incidental
   code. Explain how a change preserves them, and add tests that fail without
   the change.

## Development commands

Go is intentionally not installed on the host; every Go command runs in the
pinned container through the wrapper:

```sh
./cloudflare-go.sh test -count=1 ./...
./cloudflare-go.sh test -race -count=1 ./...
./cloudflare-go.sh vet ./...
./cloudflare-go.sh build -o bridge ./cmd/bridge
```

`scripts/test.sh` is the single entry point: it runs the same containerised
toolchain, writes every detail into a per-run folder under `.test-artifacts/`,
and prints only a short summary. `scripts/test.sh -run TestDNS` is the fast
local loop.

**When a test fails, read the run folder — never re-run to see more.**

```sh
scripts/test.sh --last                     # reprint the newest summary
cat .test-artifacts/latest/failures.txt    # every failure, with file:line
scripts/test.sh --full <test>              # one test's detail log
```

Layout: `summary.txt` (L1), `failures.txt` (L2), `detail/<suite>/<test>.log` and
`raw.log` (L3), plus `meta.txt`, `tests.txt` and `history.tsv`. `latest` links
to the newest run; runs are retained (`--prune --keep N` to delete). The
baseline, the runner's design and the crash-attribution rules live in
[docs/testing-performance.md](docs/testing-performance.md) and
[docs/decisions.md](docs/decisions.md).

Formatting is a CI gate. Before pushing, confirm it is clean — a clean run
prints nothing:

```sh
./cloudflare-go.sh gofmt -l .
```

`go.mod` declares `go 1.23.2` while the toolchain is 1.26. That is a deliberate
language floor; do not bump it as a drive-by change.

## Tests

- All Go sources live in `cmd/bridge/` as a single `package main`, so tests are
  in-package (`cmd/bridge/*_test.go`) and may touch unexported identifiers.
- Tests must be hermetic. `httptest` stands in for the Cloudflare API and SQLite
  runs in a `t.TempDir()`. **Never call the real Cloudflare API from a test.**
  The opt-in harness in `tests/live/` is the only place that talks to a live
  account, and it never runs in CI.
- Propose the smallest check that would catch the regression rather than
  running every lane. The scope-bypass battery is the one suite where
  exhaustive cases are the point.
- Every top-level test opens with `b := begin(t)` and `defer b.end()`. The
  reporting protocol uses that bracket to attribute output and to detect a test
  that died mid-run; `TestSuiteFilesHaveBrackets` fails the build if a new test
  forgets it. Assert with `b.fail` / `b.errorf` (they record the failure's
  `file:line` before failing the test) and use `b.note` for diagnostics that
  belong in the test's own log.
- `scripts/test-runner-harness.sh` is the offline gate for the runner itself:
  it exercises clean, crash, load-failure, timeout and count-drift fixtures
  against the real formatting path. Run it after touching `scripts/test.sh` or
  `scripts/test-format.py`.
- Container-level changes should also pass `bash tests/docker/smoke.sh`.

## Things that break silently

- **`cmd/bridge/openapi.json` is generated.** After changing endpoints run
  `python3 make_spec.py` (standard library only) and commit the regenerated
  file together with the handler change. `cmd/bridge/docs.html` is the
  hand-maintained reference UI and is edited directly.
- **The Dockerfile copies explicit paths** (`COPY cmd ./cmd`, then
  `go build ./cmd/bridge`). New `.go` files are picked up automatically, but a
  new non-`.go` asset under `cmd/bridge/` must be reachable by those copies or
  the build silently omits it.
- **`repo/data/` is the live ownership ledger and is gitignored.** Never commit
  it, and be aware that deleting a real `data/bridge.db` orphans every
  provisioned Worker, route, tunnel and email rule — there is no
  reconciliation.

## Pull requests

Describe what changed, why, the commands you ran and their results, and any
known limitations. Keep unrelated formatting, vendoring, or regenerated files
out of the patch. New dependencies, services, listening ports, persistent
files, or changes to the public API shape need explicit maintainer agreement
before the work starts.

## Releases (maintainers)

Releases are cut by pushing a tag to `dellarb/cloudflare_api_subdomain_bridge`;
there is no manual image build. `.github/workflows/release.yml` runs the Go
gate (gofmt, vet, tests) and, only if that passes, builds and publishes the
`linux/amd64,linux/arm64` image to GHCR and creates the GitHub release.

| Tag | Images published | GitHub release |
| --- | --- | --- |
| `vX.Y.Z` (stable) | `X.Y.Z`, `vX.Y.Z`, `X.Y`, `latest` | full release, notes from the `## [X.Y.Z]` section of `CHANGELOG.md` |
| `vX.Y.Z-alpha.N` | `X.Y.Z-alpha.N`, `vX.Y.Z-alpha.N`, `alpha` | prerelease, generated notes |
| `vX.Y.Z-beta.N` / `-rc.N` | the version tags and `beta` | prerelease, generated notes |

Prereleases never move `latest` or `stable`. Any other tag shape fails the
release job before anything is published.

To cut a release:

1. On a branch, move the `## [Unreleased]` entries in `CHANGELOG.md` into a new
   `## [X.Y.Z] - YYYY-MM-DD` section, including upgrade notes. Keep the
   `## [X.Y.Z]` heading verbatim — the release job extracts it for the GitHub
   release body. Merge it to `main` once CI is green.
2. Tag the merged commit and push the tag:

       git tag -a vX.Y.Z -m "Cloudflare Subdomain Bridge vX.Y.Z"
       git push upstream vX.Y.Z

3. Watch the Release workflow. Then check that
   `ghcr.io/dellarb/cloudflare_api_subdomain_bridge:X.Y.Z` exists (plus `X.Y`,
   `latest` and `stable` for a stable tag) and that the GitHub release was
   created with the changelog body.

Before the first stable tag, the live acceptance checklist in
[`tests/live/README.md`](tests/live/README.md) must have been run against a
disposable zone, and the Docker smoke test must pass.

## License

By submitting a contribution, you agree that it may be distributed under the
repository's [MIT License](LICENSE).
