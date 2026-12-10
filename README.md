# Cloudflare Subdomain Bridge

**Give agents a Cloudflare API key that can only touch what you let it.**

You want an AI agent, script, or teammate to manage DNS, tunnels, Workers, or
email routing — but handing over your Cloudflare API token means handing over
your **entire account**. The bridge sits in the middle: one privileged upstream
token stays locked inside, and each client gets its own bearer key scoped to
**one subdomain and only the services you approve**. Everything else is refused
at the edge.

> **V1 alpha — preview.** Builds and passes offline mocked-Cloudflare tests, but
> has **not** been end-to-end tested against a live account. An opt-in
> live-acceptance harness is provided in `tests/live/`; try it on a disposable
> test zone first, especially for Workers, tunnels, and email.

![Agent requests go through the bridge: permitted subdomains pass, unrelated domains are blocked](docs/api-access-flow.png)

*Example: a client scoped to `hermes.example.com` may manage `app.hermes.example.com`, but not `other.example.com`.*

## Why it exists

- **Least privilege by default.** A client scoped to `hermes.example.com` cannot
  touch `mail.example.com`, other zones, or unrelated services.
- **No raw token sprawl.** Only the bridge holds the Cloudflare credential;
  clients never see it and it is never logged.
- **Narrow operations, not a proxy.** Clients can list/create/delete DNS records,
  manage their own tunnels, deploy small Workers, and configure exact-address
  email rules — not arbitrary Cloudflare API calls.
- **Auditable ownership.** A local SQLite ledger tracks which Workers, routes,
  tunnels, and email rules the bridge provisioned, and blocks out-of-band drift.
- **Self-hosted, single container.** No SaaS middleman, no external CDN.

## What each client can do

Permissions are opt-in per client (`dns`, `workers`, `tunnels`, `email`):

- **DNS** — list/get/create/replace/delete `A`, `AAAA`, `CNAME`, `TXT`, `MX`
  records inside scope. Wildcards rejected; `_acme-challenge` allowed.
- **Tunnels** — create remotely managed Cloudflare tunnels, fetch connection
  tokens, map scoped public hostnames (+ their DNS CNAMEs), delete empty tunnels.
  No private-network routing or arbitrary tunnel config.
- **Workers** — deploy small JS module Workers, update code, and route to an exact
  approved hostname. Not full Wrangler compatibility (no bindings/assets).
- **Email Routing** — list/create/delete exact-address rules (`drop`, `forward`
  to verified destinations, or an owned Email Worker). No catch-alls.

Plus `/docs` (built-in interactive API browser), `/openapi.json` (OpenAPI 3.1),
`/healthz`, and `/api/v1/me`.

Hostnames must be lowercase ASCII (use the punycode form, e.g.
`xn--mnchen-3ya.example.com`, for internationalised names) with no trailing
dot, port, wildcard, or uppercase. Underscore labels such as
`_acme-challenge` are accepted for DNS names only.

### Implicit permissions between modules

Granting one module can include a narrow, documented side effect in another:

| Grant | Also allows | Guardrail |
|---|---|---|
| `tunnels` | Creating/deleting the proxied CNAME for a hostname published on your tunnel | Only through the tunnel API — the DNS API refuses tunnel-managed records (409) for every client |
| `email` + a Worker you own | An Email Routing rule whose action is that Worker | The Worker must be created by the same client (`workers` permission); another client's or an unmanaged Worker is refused |
| `workers` (routes) | Routing a Worker on a hostname | The bridge does **not** create DNS. The hostname needs a proxied DNS record first, which needs the `dns` permission (by you or the operator) |
| `dns` | Reading/modifying **any** record inside your scope, including records that pre-date the bridge | DNS is scope-based, not ownership-ledger based; scopes are disjoint per client. Tunnel-managed records are the one exclusion |

## Quick start (Docker Compose)

```bash
mkdir -p /opt/cloudflare-bridge && cd /opt/cloudflare-bridge
# Download the Compose file and example environment.
curl -fsSLO https://raw.githubusercontent.com/dellarb/cloudflare_api_subdomain_bridge/main/docker-compose.yml
curl -fsSLo .env.example https://raw.githubusercontent.com/dellarb/cloudflare_api_subdomain_bridge/main/.env.example
cp .env.example .env
chmod 600 .env

# Edit .env: real Cloudflare credentials + at least one client.
# Generate each client key with:  openssl rand -hex 32

mkdir -p data && sudo chown 10001:10001 data && sudo chmod 700 data
docker compose pull
docker compose up -d
docker compose logs --tail=50
```

Compose pulls the public image `ghcr.io/dellarb/cloudflare_api_subdomain_bridge:latest`.
To pin a release, set `BRIDGE_IMAGE_TAG` in `.env` to a version such as `1.2.3`
(release tags are published both with and without the leading `v`). The SQLite
ledger persists in `./data`; back it up together with `.env`.

Compose publishes on **127.0.0.1:8080** by default. Front it with HTTPS or an
authenticated private network — the listener itself is plaintext HTTP.

### Minimum `.env`

```dotenv
CF_API_TOKEN=your_scoped_cloudflare_api_token
CF_ACCOUNT_ID=your_cloudflare_account_id
CF_ZONE_ID=your_cloudflare_zone_id
CF_ZONE_NAME=example.com

BRIDGE_LISTEN_ADDR=0.0.0.0     # container bind host (bare host, not host:port)
BRIDGE_HOST_BIND=127.0.0.1     # host interface Compose publishes on
BRIDGE_PORT=8080
BRIDGE_DATA_DIR=/data

# JSON: key + subdomain scope + which modules this client may use
BRIDGE_CLIENT_HERMES='{"key":"<openssl rand -hex 32>","scope":"hermes.example.com","descendants":true,"permissions":["dns","workers","tunnels","email"]}'
BRIDGE_CLIENT_MAIL='{"key":"<another long random key>","scope":"mail.example.com","descendants":true,"permissions":["dns","email"]}'
```

- `descendants:true` allows the host **and** subdomains (`app.hermes.example.com`);
  `false` allows the exact host only. Overlapping scopes are rejected at startup.
- Clients live **only** in `.env`. Changing them needs
  `docker compose up -d --force-recreate`. There is no admin API.
- Upstream token needs, per enabled module (create a scoped API token scoped
  to the one account/zone; never a Global API key):

  | Module | Cloudflare token permissions |
  |---|---|
  | DNS | Zone · DNS · Edit |
  | Workers | Zone · Workers Routes · Edit; Account · Workers Scripts · Edit |
  | Tunnels | Account · Cloudflare Tunnel · Edit |
  | Email | Zone · Email Routing Rules · Edit |

  DNS and zone reads also rely on Zone · Zone · Read in practice; add it if
  Cloudflare rejects a listing. The bridge fails closed (502, no partial
  writes) when a permission is missing.

### Run from source (no Docker)

Go is not required on the host in this repo — the wrapper runs the same image as
the Dockerfile:

```bash
./cloudflare-go.sh test ./...
./cloudflare-go.sh vet ./...
./cloudflare-go.sh build -o bridge .
BRIDGE_LISTEN_ADDR=127.0.0.1 BRIDGE_PORT=8080 \
  BRIDGE_CLIENT_HERMES='{"key":"...","scope":"hermes.example.com","descendants":true,"permissions":["dns"]}' \
  CF_API_TOKEN=... CF_ACCOUNT_ID=... CF_ZONE_ID=... CF_ZONE_NAME=example.com \
  ./bridge
```

With a local Go 1.23+ toolchain (`go.mod` declares the 1.23 language floor;
the Dockerfile builds with 1.26) and SQLite dev headers, the equivalent is
`go test ./...`, `go vet ./...`, `CGO_ENABLED=1 go build -o bridge .`.

### Try it

```bash
export BRIDGE_URL='http://127.0.0.1:8080'
export CLIENT_KEY='your_own_client_key'
curl -sS -H "Authorization: Bearer $CLIENT_KEY" "$BRIDGE_URL/api/v1/me"

curl -sS -X POST "$BRIDGE_URL/api/v1/dns" \
  -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
  -d '{"name":"app.hermes.example.com","type":"A","content":"192.0.2.50","ttl":1,"proxied":false}'
```

Open `http://127.0.0.1:8080/docs` for the full endpoint list.

### Agent integration (Python, stdlib only)

Anything that can speak HTTP works — the OpenAPI document at
`/openapi.json` is enough for a client generator. Minimal hand-rolled example:

```python
import json, urllib.request

BASE, KEY = "http://127.0.0.1:8080", "your_client_key"

def call(method, path, body=None):
    req = urllib.request.Request(
        BASE + path, method=method,
        data=json.dumps(body).encode() if body else None,
        headers={"Authorization": f"Bearer {KEY}", "Content-Type": "application/json"},
    )
    with urllib.request.urlopen(req, timeout=30) as r:
        return r.status, json.load(r)

print(call("GET", "/api/v1/me"))
print(call("POST", "/api/v1/dns", {
    "name": "app.hermes.example.com", "type": "A",
    "content": "192.0.2.50", "ttl": 1, "proxied": False,
}))
```

## Things to know before production

- **This is a permission boundary, not a separate account.** A host admin with
  env access still holds the real token. Worker *code* is executable — only
  *route assignment* is scoped; the bridge does not sandbox Worker code (it
  uploads with no bindings and disables `workers.dev` + preview URLs, but the
  script itself can call any public URL). Bridge-created Workers carry no
  secrets. Script content is not fingerprinted: detecting an out-of-band
  replacement of a same-named Worker would require a privileged Cloudflare
  actor, so keep the upstream token scoped and the operator account careful.
- **One account + one zone per instance.** No admin API. Back up `./data` and
  `.env`; losing the SQLite ledger orphans previously provisioned resources.
  The database records which zone/account it belongs to and refuses to start
  against a different one.
- **Client names are permanent identities.** Ledger ownership is keyed by the
  client name (`BRIDGE_CLIENT_<NAME>`), so never reuse a name for a different
  person or scope — the new client would inherit the old one's resources
  (scope re-checks still apply, and startup warns). Retirements: delete the
  env entry and remove that client's resources first, or clear `data/`.
- **Cloudflare is live state, SQLite is the ledger.** Some operations read live
  state and return `409` on drift; manual reconciliation may be needed.
  Deletes are idempotent against upstream 404s so an out-of-band deletion can
  be cleaned up through the API.
- **DNS changes are immediate.** Conflicting creates are rejected (`409`);
  `PATCH` replaces a record within the client's namespace — size scopes carefully.
- **Email Routing** must already be enabled/configured (including MX) and
  destinations verified in Cloudflare; no catch-all support. A `forward`
  destination may be any verified address, including outside your scope — the
  bridge cannot scope-check an external mailbox.
- **Worker routes** need a suitable proxied DNS record and are Routes, not
  Custom Domains. Deep subdomains may need extra TLS coverage (the bridge issues
  no certs). The label `routes` is reserved and cannot be a Worker name.
- **Tunnel connector tokens are powerful** — keep them secret and rotate on
  exposure. `localhost` in a service origin means the `cloudflared` host.
  More importantly, a tunnel client can point a published hostname at **any
  http/https origin reachable from the `cloudflared` host** — including
  localhost and LAN services. Subdomain scoping does not isolate the
  connector's network position: only grant `tunnels` to clients you trust
  with whatever the connector host can reach, and run `cloudflared` on a host
  that exposes nothing you would not publish. WARP/private-network CIDR
  routing is not supported.
- **No HA / not atomic.** No concurrent instances on one DB; Cloudflare→SQLite
  steps can partially fail (the bridge rolls back what it can and tells you
  exactly what to reconcile when it cannot). Back up before upgrades.
- Only a simple in-memory per-client rate limit (`BRIDGE_RATE_PER_MIN`, default
  120) — use Cloudflare quotas and a reverse proxy in production.

## Backup, restore, and rotation

```bash
# Back up (stop first for a consistent copy; WAL mode tolerates copies, but
# stopped is simplest and safest)
docker compose stop
tar czf bridge-backup.tgz data .env
docker compose start

# Restore on a clean host: untar, then start with the SAME zone/account
# config the database was created with. A mismatched CF_ZONE_ID/CF_ACCOUNT_ID
# is refused at startup — restore the matching .env, or start fresh with an
# empty data/ and reconcile orphans in Cloudflare by hand (bridge tunnels and
# email rules are named cfb-<client>-*; Workers keep their chosen labels).
mkdir -p data && sudo chown 10001:10001 data && sudo chmod 700 data
docker compose up -d

# Rotate one client's key: replace its "key" in .env (same name/scope, or a
# new unused name), then recreate. The old key stops working at restart;
# resources stay put because ownership follows the client name.
docker compose up -d --force-recreate
```

If the container exits with a database-open error, `./data` is usually owned
by the wrong user — `sudo chown 10001:10001 data` fixes most installs.

## Testing

Tests are hermetic: `httptest` stands in for the Cloudflare API and exercises
auth, config conflicts, DNS scope boundaries, Worker/Email ownership, tunnel
token isolation, SQLite persistence and rollback, and hostname fuzzing.

```bash
./cloudflare-go.sh test ./...
./cloudflare-go.sh test -race ./...
./cloudflare-go.sh test -run=FuzzValidHostScopeBoundary -fuzz=FuzzValidHostScopeBoundary -fuzztime=30s .
bash tests/docker/smoke.sh   # builds the image and smoke-tests a clean install
```

Live acceptance tests against a disposable zone are opt-in and never run in
CI — see `tests/live/README.md`. They have not been executed against a real
account yet; that is the remaining pre-release step.

## License

MIT; see `LICENSE`.
