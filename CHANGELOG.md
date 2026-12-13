# Changelog

All notable changes are documented here. This project follows
[Keep a Changelog](https://keepachangelog.com/) loosely while pre-1.0.

## [Unreleased]

### Changed

- The test runner is now the single entry point and prints only a short
  summary. Every run writes a layered run folder under `.test-artifacts/`
  (`latest` links to the newest): `summary.txt` (counts, elapsed, first
  failures inline), `failures.txt` (every failure with `file:line`),
  `detail/<suite>/<test>.log`, the unfiltered `raw.log`, plus `meta.txt`,
  `tests.txt` and an append-only `history.tsv`. **Read the run folder instead
  of re-running to see more.** New flags: `--last` (reprint the newest summary
  without running), `--full <test>`, `--exact <test>`, `--prune --keep N`, and a
  wall-clock timeout. The existing invocation contract is unchanged
  (`-run X`, `-- <go test args>`, `-race`, bare invocation → `./...`).

- The offline test suite runs roughly **4–5× faster** (in-container ~6.6 s →
  ~1.1 s; wall clock through the Docker wrapper ~9 s → ~2.3 s) with the same
  tests and assertions. The dominant cost was a per-test SQLite fsync when each
  throwaway `t.TempDir()` database was created; tests now open that database
  with `synchronous=OFF` (production keeps full durability), and the one
  maintenance-scheduler test waits on the real wake signal instead of a fixed
  one-second tick. `scripts/test.sh` adds host-aware sizing, an always-on full
  log plus a one-line summary, run metadata and an append-only ledger. See
  [docs/testing-performance.md](docs/testing-performance.md).

### Added

- A test that dies mid-run (panic, `SIGKILL`, timeout) is reported as **ERROR**
  against its own source line instead of being silently absent, and a
  whole-file load failure is a standalone **CRASH** row. The runner cross-checks
  its own record count against the suite's summary and prints `COUNT MISMATCH`
  (never `PASS`) if they disagree. `scripts/test-runner-harness.sh` is the
  offline fixture gate for the runner; crash probes (`-tags crashprobe`)
  produce genuine mid-test deaths and never appear in the normal suite.

- The API reference served at `/` and `/docs` now shows an **Administrator
  sign-in** button linking to `/admin`, so a human who opens the bare bridge
  URL finds the login without knowing the path. The button is hidden when a
  dedicated `BRIDGE_ADMIN_PORT` is configured, because the API listener
  rejects every `/admin` route in that mode. API clients still receive the
  documentation page unchanged.

### Fixed

- The first-run Settings connection panel now starts with only the API token and
  **Discover accounts and zones** action, with consistent spacing between them.
  Account and zone fields appear after discovery (including the manual-entry
  fallback). The preference cards use a compact, responsive three-column grid,
  no longer stretch to fill empty space, and leave a much smaller gap before
  **Save settings**.

- A fresh checkout with a Docker-created (root-owned) `./data` bind mount no
  longer restart-loops on `cannot write to data directory /data`. The image
  entrypoint starts as root, takes ownership of the data directory and
  tightens it to `0700`, then drops to UID/GID 10001 with `setuid` and execs
  the bridge, so the bridge process still never runs as root. The entrypoint
  needs `CAP_SETUID` and `CAP_SETGID` on top of `cap_drop: [ALL]`; the shipped
  compose file adds exactly those two, and a missing capability is reported
  instead of silently leaving the bridge running as root. The no-argument
  `sudo chown 10001:10001 data` step is gone from the quick start.

### Added

- Admin timezone setting: an IANA zone (default UTC) chosen in Settings,
  stored with the other settings in SQLite, and used for server log
  timestamps and times shown in the console. Tzdata is embedded in the
  binary, so named zones resolve on the runtime image without system
  zoneinfo.

- `CONTRIBUTING.md` (development commands, hermetic-test rule, generated
  `openapi.json`, Dockerfile `COPY` gotcha, release procedure) and
  `THIRD_PARTY_NOTICES.md` covering only the components shipped in the release
  image (system SQLite, CA certificates, Debian base). No dependencies, no
  vendored frontend assets.
- Release workflow rewritten: prereleases (`-alpha.N`, `-beta.N`, `-rc.N`) now
  publish versioned tags plus a channel tag and never move `latest`/`stable`;
  stable tags additionally publish `X.Y`, `latest` and `stable`. Unsupported
  tag shapes fail the job before publishing. The workflow now creates the
  GitHub release (changelog body for stable, generated notes for prereleases),
  and the gate also compiles the binary.
- README quick start: a single copy-pasteable `docker-compose.yml` with the
  administrator credential inline, so a fresh deployment needs no `.env` file.
  A test asserts the documented example password passes startup validation.
- Opt-in live acceptance harness in `tests/live/` (never runs in CI) and a
  clean-install Docker smoke test in `tests/docker/smoke.sh`.
- CI workflow running gofmt, vet, tests, and race tests on pushes and pull
  requests (previously tests ran only on release tags).

### Changed

- The Settings page is one form with one **Save settings** button instead of
  four cards each with its own save. Connection, refresh interval, time zone
  and activity retention are written together (the connection is only sent
  when one of its fields is filled in). The time zone is detected from the
  browser and pre-selected until an operator saves an explicit choice, so a
  fresh instance no longer starts on UTC for everyone. `Settings.timezoneSet`
  records whether a zone was ever chosen.

- Runtime image moved from `debian:bookworm-slim` + an `apt-get upgrade`
  layer to Google's distroless glibc base, with `libsqlite3.so.0` and the
  CA bundle copied explicitly from the builder. Roughly a quarter of the
  previous image size on the same measurement, no shell or package manager
  in the runtime image, UID 10001 unchanged. The release workflow now
  always re-pulls base/build images (`pull: true`).

### Fixed (release hardening)

- DNS API now refuses tunnel-managed records for **every** client, not just
  the record's owner, and refuses to create/rename onto tunnel hostnames —
  a scope change can no longer expose tunnel DNS to another client.
- DNS list excludes malformed live names (e.g. wildcard records).
- Worker route, email rule, and tunnel creation now roll back the live
  Cloudflare resource when recording ownership in SQLite fails, instead of
  orphaning it; hostname publish rolls back ingress + DNS likewise.
- Deletes clean up the ledger row when Cloudflare reports the resource is
  already gone (404), instead of stranding it behind a permanent 502.
- Worker label `routes` is reserved (it collides with the routes endpoints).
- Email local parts reject `*` and leading/trailing/consecutive dots;
  forwarding destinations are validated (local part + hostname); email list
  re-checks current scope like delete does.
- Client env JSON rejects trailing data after the object.
- Tunnel service URLs reject empty query markers and out-of-range ports;
  hostname delete tolerates legacy rows without a stored DNS ID.
- Hardening: unauthenticated audit writes are rate-limited per source IP,
  request logs use the escaped path (no log injection), the healthcheck
  honours a non-default listen IP, and the SQLite file is created `0600`.
- Dockerfile runtime stage upgrades base packages at build time (local
  Trivy HIGH/CRITICAL count 31 → 15; the remainder are unfixed in Debian
  bookworm and in components the bridge does not exercise).

### Changed

- Repository layout: all Go sources, the embedded assets (`openapi.json`,
  `docs.html`) and the `admin/` UI now live under `cmd/bridge/`, leaving the
  repo root for build files and docs. Still a single `package main`; only the
  paths moved, not the code. Dockerfile, `make_spec.py`, `.gitignore` and the
  build wrapper's documented command were updated to match.
- OpenAPI document version aligned to `0.1.0-alpha` (was `1.0.0-alpha`) and
  regenerated with `make_spec.py`.

## [0.1.0-alpha] — prepared, not yet tagged

First public alpha. Scope-based Cloudflare permission bridge: env-configured
clients with per-subdomain scope and per-module permissions (DNS, Workers,
tunnels, Email Routing), SQLite ownership ledger, single-container Docker
deployment. Live acceptance against a real Cloudflare account is still
outstanding (see `tests/live/README.md`); do not treat this alpha as
production-validated until that checklist has been run.
