# Live acceptance tests (opt-in, disposable zone only)

`acceptance.py` exercises the bridge against a **real Cloudflare account**
through a disposable zone you control. It is the release gate the offline
mock tests cannot replace. It must never run against production zones or in
CI, and it refuses to run without explicit operator intent (see guards in
the script).

Status at the v0.1.0-alpha cut: **not yet executed against a live account.**
Run it, fix what it finds (token permissions and response shapes are the
usual suspects), and only then tag a release.

## Prerequisites

1. A disposable Cloudflare zone (e.g. a spare domain or a subdomain zone you
   can freely create/delete records in). Record its name as `LIVE_ZONE_NAME`.
2. A scoped API token for the bridge with only the permissions the modules
   under test need (see the per-module table in the top-level README).
   Email Routing must be enabled on the zone (with MX) for the email phase,
   and any forward destination must already be verified in Cloudflare.
3. Start the bridge, sign in at `/admin`, and connect the disposable zone in **Settings**. Create these three clients in **Clients** and copy their generated keys:

   | Client | Scope | Descendants | Permissions |
   | --- | --- | --- | --- |
   | A | `alpha.<ZONE>` | Yes | DNS, Workers, Tunnels, Email Routing |
   | B | `beta.<ZONE>` | Yes | DNS, Workers, Tunnels, Email Routing |
   | C | `gamma.<ZONE>` | No | DNS |

   Use scopes without pre-existing DNS records for the optional Worker route HTTP check.

## Run

```bash
export BRIDGE_URL='http://127.0.0.1:8080'   # or your HTTPS bridge URL
export LIVE_ZONE_NAME='<ZONE>'
export LIVE_ZONE_CONFIRM='<ZONE>'          # must match exactly
export CLIENT_A_KEY='...'                  # LIVEA key
export CLIENT_B_KEY='...'                  # LIVEB key
export CLIENT_C_KEY='...'                  # LIVEC key
export BRIDGE_LIVE_ACCEPTANCE=1

python3 tests/live/acceptance.py
```

What it checks (each line prints PASS/FAIL/SKIP):

- **Restricted client C**: workers/tunnels/email denied, descendant and
  foreign-scope DNS denied, exact-host DNS allowed.
- **DNS**: create/list/get/patch/delete for A, AAAA, TXT, MX, CNAME;
  duplicate and wildcard rejection; B cannot read/patch/delete A's records
  by ID and A's list never contains B's records (and vice versa).
- **Workers**: create (exact-name reservation), duplicate label, B cannot
  update/delete/route A's Worker, route create/duplicate/foreign-delete,
  delete-with-route refusal, script update. Optional real HTTP fetch
  through the route (`CHECK_WORKER_HTTP=1`; needs a proxy cert covering the
  scope host — a single-label scope under the zone is covered by the zone's
  `*.zone` certificate, deeper scopes may not be).
- **Email**: drop rule create/duplicate/list/delete (second delete is 404),
  wildcard local part rejected, B cannot delete A's rule or see it listed,
  rule-to-own-Worker allowed, rule-to-B's-Worker denied, forward rule when
  `FORWARD_DESTINATION` is set to a verified address. Set `SKIP_EMAIL=1` to
  skip the phase if Email Routing is not enabled on the test zone.
- **Tunnels**: create, B cannot read the tunnel or fetch its token,
  owner token retrieval, publish (incl. duplicate), out-of-scope and
  non-http publishes rejected, DNS API refuses the tunnel-managed CNAME,
  B cannot unpublish, delete-with-hostname refusal, unpublish + delete.
  Optional real HTTP through the tunnel (`CHECK_TUNNEL_HTTP=1`,
  `TUNNEL_ORIGIN=http://127.0.0.1:8080`): the script pauses while you run
  `cloudflared tunnel run --token <token>` on the origin host. The token is
  printed only with `PRINT_TUNNEL_TOKEN=1`; otherwise fetch it yourself via
  `GET /api/v1/tunnels/<id>/token`.
- **Public DNS resolution** (`CHECK_DNS_RESOLUTION=1`): polls the public
  resolver for the patched A record.
- **Unmanaged Worker protection** (optional): pre-create a Worker named e.g.
  `live-acc-preexisting` directly in Cloudflare (outside the bridge), set
  `PREEXISTING_WORKER_LABEL=live-acc-preexisting`, and the script verifies
  the bridge refuses to take the name (409) and leaves the Worker alone.

Everything the script creates is uniquely named (`acc<hex>…`) and deleted
again in its cleanup pass; leftover resources are reported as a FAIL with
their IDs. Persistence across a bridge restart: run the script once, restart
the bridge container mid-way is not supported — instead, create a record via
the bridge, `docker compose restart`, and confirm `GET /api/v1/dns` still
lists it and a tunnel token still resolves before deleting it.

## Interpreting failures

- Many `502`s on one module: the upstream token is probably missing a
  permission for that module (see README matrix) — test the saved connection in Settings and check the service permissions in Cloudflare. Note the failure, fix the token, re-run.
- `409` on scan/delete: live state drifted from the ledger. If the script
  created it, clean the named resource in Cloudflare manually and use a
  fresh run; do not "fix" the bridge test by loosening drift checks.
- Worker create 409s: a same-named Worker or leftover route from an earlier
  aborted run exists in the account/zone. Find it in the dashboard
  (Workers & Pages / Workers routes) and remove it.

## Administration acceptance

On the same disposable zone, verify discovery and manual IDs, replace the token with an equally scoped token, and confirm existing client keys and resources remain usable. Exercise enable/disable, a permission change, and key rotation against `/api/v1/me` and the relevant service endpoint.

Create one DNS record directly in Cloudflare and one via a client. Refresh and confirm they appear as unmanaged and managed respectively. Change the managed record externally, refresh, verify deletion is blocked, restore the original value, and confirm individual deletion. Re-create managed resources, delete one directly in Cloudflare, refresh, and verify the stale ownership activity. Use **Delete client and resources** for the remaining test resources and check that the unmanaged record survives. Remove the directly created test record in Cloudflare.

Repeat with a dependent Worker route, Email Routing rule, and tunnel hostname. Test cleanup while the token lacks write access, restore the token, and retry against the disabled client. Restart the container and restore a protected backup in an isolated instance to verify persistence. Run a separate operator UAT and security review before requesting approval to release.
