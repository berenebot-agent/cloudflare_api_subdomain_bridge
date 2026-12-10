# Security policy

## Reporting a vulnerability

Please do **not** open a public issue with exploit details.

Use [GitHub private vulnerability reporting](https://github.com/dellarb/cloudflare_api_subdomain_bridge/security/advisories/new)
("Report a vulnerability" under the repository's Security tab) if it is
enabled. If private reporting is not available, open a minimal public issue
saying only that you would like to report a security problem, and a maintainer
will arrange a private channel.

Include, if you can: affected version/commit, the endpoint and client scope
involved, a minimal reproduction, and the impact you observed. Reports about
the permission boundary (a client touching resources outside its scope or
permissions) are the highest priority.

Please do not test against anyone else's deployment, and do not include real
client keys, Cloudflare tokens, or tunnel connector tokens in a report —
redact them; a token pasted into an issue must be treated as compromised.

## Supported versions

The bridge is pre-1.0. Only the latest tagged alpha (`v0.1.0-alpha` and
later) receives security fixes; older tags will not be back-patched. Pin a
`BRIDGE_IMAGE_TAG` in production so upgrades are deliberate, and back up
`./data` and `.env` before upgrading.

## Scope and posture (what the bridge does and does not promise)

Read `README.md` "Things to know before production" for the full list. In
short:

- Client keys and scopes are env-only; one upstream Cloudflare token, one
  account and zone per instance. Anyone with host/env access is fully trusted.
- Subdomain scoping is an API permission boundary, **not** network or
  runtime isolation: Worker code runs with Cloudflare's privileges (no
  bindings are attached by the bridge), and tunnel origins are whatever the
  `cloudflared` host can reach. Scope does not make an untrusted client safe
  to hold `workers`/`tunnels` permissions.
- The listener is plaintext HTTP. Keep it on loopback or behind HTTPS / an
  authenticated private network.
- Tunnel connector tokens are returned only to the owning client and are
  never logged, but they are bearer credentials for the tunnel: handle them
  as secrets everywhere else.

## Operator checks before reporting

- `GET /api/v1/me` shows the scope/permissions the bridge sees for a key.
- Server logs record method/path/status per request (no keys or tokens) and
  the audit table in `data/bridge.db` records client/route/status.
- A `409` usually means live Cloudflare state drifted from the ledger — that
  is the bridge failing closed, not necessarily a vulnerability.
