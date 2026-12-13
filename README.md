# Cloudflare Subdomain Bridge

Give an agent, script, or teammate a bearer key limited to one subdomain and the Cloudflare services you choose. The bridge uses one Cloudflare account and zone, one SQLite database, and one container.

This is a V1 alpha. Live Cloudflare acceptance on a disposable zone, independent UAT, and security review are release gates. See the [live acceptance guide](tests/live/README.md).

## Quick start

1. Create a directory and put this `docker-compose.yml` in it. Set the administrator password to your own value of at least 12 characters; the bridge refuses to start on placeholder-looking passwords.

   ```yaml
   services:
     cloudflare-bridge:
       image: ghcr.io/dellarb/cloudflare_api_subdomain_bridge:latest
       restart: unless-stopped
       environment:
         BRIDGE_ADMIN_USERNAME: admin
         BRIDGE_ADMIN_PASSWORD: pick-a-long-password-here
       ports:
         - "127.0.0.1:8080:8080"
       volumes:
         - ./data:/data
   ```

2. Start it.

   ```sh
   docker compose up -d
   ```

   The container starts as root for one step: it takes ownership of `data/` (which Docker may have created as root) and tightens it to `0700`, then drops to UID 10001 before the bridge starts. The bridge itself never runs as root. Building from a clone instead of the published image? Replace the `image:` line with `build: .` and run `docker compose up -d --build`.

3. Open [the administration interface](http://127.0.0.1:8080/admin) and sign in — the API reference at the bare URL has an **Administrator sign-in** button that goes there. A fresh instance opens Settings without requiring Cloudflare access to start.

### First steps

1. Enter a scoped Cloudflare API token. Discover accounts and zones, or enter the account ID, zone ID and zone name manually. Save the connection and review any service access warnings.

2. Open **Clients**, add a client, and choose its scope and service permissions. The bridge generates the key. Use **Copy** beside the masked key and **Copy URL** beside API documentation to share the client credentials and endpoint reference.

![Clients administration with a managed DNS record, a discovered record, and masked client keys](docs/admin-clients.png)

![Settings showing Cloudflare connection, refresh controls, and activity retention](docs/admin-settings.png)

### Configuration

The quick start above is the whole configuration: the administrator credential is passed as environment variables, because the bridge has no first-run setup page. The repository's `docker-compose.yml` reads them from a `.env` file instead, which is a tidier option for a long-lived deployment; `.env.example` lists every variable it understands, including the image tag, container name, host bind and rate limit. Credential changes take effect when the container is recreated.

### Listeners

The API defaults to port 8080. The example above publishes it on host loopback. With no separate admin port, `/admin` is on that listener and the docs page at `/` links to it. For a dedicated listener, set `BRIDGE_ADMIN_PORT=8081` and add the bundled override.

```sh
docker compose -f docker-compose.yml -f docker-compose.admin.yml up -d
```

The admin interface is then at [port 8081](http://127.0.0.1:8081/admin) and the API listener rejects all admin routes. Keep using both files for Compose operations. This override is written for the repository's `docker-compose.yml`; if you use the quick start file above, add the port mapping to it directly. The override publishes on loopback by default. `BRIDGE_HOST_BIND` and `BRIDGE_ADMIN_HOST_BIND` control the respective host binds. `BRIDGE_LISTEN_ADDR` controls the bind address inside the process for both listeners.

Both listeners use plain HTTP. Terminate HTTPS at an external reverse proxy for remote access, restrict access to the admin listener, and have the proxy overwrite `X-Forwarded-Proto` with `https` for HTTPS requests so the session cookie gets the Secure flag. If the proxy serves the API on a different hostname or external port, share that public URL with clients. Administrator sessions are held in memory and end on restart. Changes to the administrator environment credentials require container recreation.

### Cloudflare token permissions

Scope the API token to the selected account and zone. Include **Zone Read** for connection validation and discovery. Account discovery may also require **Account Settings Read**. Manual account ID entry works without account listing rights.

| Service | Token permissions |
| --- | --- |
| DNS | Zone · DNS · Edit |
| Workers | Account · Workers Scripts · Edit and Zone · Workers Routes · Edit |
| Tunnels | Account · Cloudflare Tunnel · Edit and Zone · DNS · Edit |
| Email Routing | Zone · Email Routing Rules · Edit |

Email Routing must already be enabled in Cloudflare. Forwarding destinations must be verified. Worker cleanup also checks live Email Routing dependencies. The connection test checks zone/account identity and attempts reads for each service. Cloudflare does not establish write access through those reads. Confirm write permissions on the disposable zone before rollout.

Replace the saved token in Settings. The new token takes effect when validation and saving succeed, and the client keys and ownership remain assigned to the same clients. Replacement requires read access to services used by existing clients or ownership records. Changing the account or zone requires removing all clients and clearing the managed resource ledger through normal cleanup.

## Clients and the API

A scope is a DNS subdomain inside the configured zone. The optional descendant setting also grants access to names below it. The bridge rejects overlapping scopes, including when one of the clients is disabled. Scopes and the descendant setting can only change once the client's managed resources are gone. A client's internal identity survives name edits and credential rotation.

| Service | Client operations |
| --- | --- |
| DNS | List, get, create, replace and delete scoped `A`, `AAAA`, `CNAME`, `TXT` and `MX` records. Underscore labels such as `_acme-challenge` work in DNS only. |
| Workers | Create and update JavaScript module Workers, add exact-host routes, and remove owned routes and Workers. Routes require suitable proxied DNS. |
| Tunnels | Create remotely managed tunnels, get connector tokens, publish scoped hostnames with their CNAME records, and remove owned hostnames and empty tunnels. |
| Email Routing | Manage exact-address rules for drop, forward to a verified destination, or deliver to an owned Worker. |

Service permissions default to off. Permissions, enable/disable changes, and rotation take effect without restarting. Disabling a client revokes its key while preserving resources. A key can be revealed again in the admin UI. Keys are always generated by the bridge (use rotate to replace one); there is no way to supply your own.

The interactive API reference is at `/docs`, the schema at `/openapi.json`, and the health check at `/healthz`. Clients can inspect their own permissions with a bearer key.

```sh
curl -fsS -H "Authorization: Bearer $CLIENT_KEY" http://127.0.0.1:8080/api/v1/me
```

Client keys and administrator sessions authenticate separately. The API preserves scope-based operations on existing DNS records in the client's namespace, with an ownership guard for records assigned to other clients and CNAMEs managed by the tunnel API.

## Resources and activity

Expand **Resources** on a client to see records grouped by service; **Reload** in that heading refreshes the snapshot and redraws that client's list. **Managed** records have an ownership entry in SQLite. **Unmanaged** records are observable in the client's namespace and are read-only in the admin UI. **Modified** means an upstream resource differs from the stored identity or configuration the bridge can compare. **Missing** means a tracked resource was absent from a successful listing and still needs positive confirmation.

The bridge queries Cloudflare every five minutes by default and schedules a refresh after resource changes. Set the interval to zero for manual refresh using **Refresh now** or a client's **Reload** button. Refresh uses paginated Cloudflare listings, retains last known state for failed services and removes stale ownership only when absence is confirmed. The in-memory resource snapshot and refresh status are rebuilt after restart. A refresh does not adopt or repair resources. The cache is for display and mutations still check the live Cloudflare state and ownership.

Delete a managed resource individually, delete a client with an empty ledger, or review and confirm **Delete client and resources**. Bulk cleanup disables the client first, removes dependent routes, rules and hostnames before their parent resources, and stops at the first failure. Inspect the remaining items and retry. If Cloudflare drift blocks deletion, review and resolve it in Cloudflare. Administrative cleanup never deletes unmanaged records.

Expand **Recent activity** to see the latest operations and outcomes. Settings controls activity retention and clearing, and a timezone selector (default UTC) that drives server log timestamps and the times shown in the console; it is stored with the other settings in SQLite. The activity storage estimate is distinct from actual database file size, including SQLite's WAL and shared-memory sidecars. Clearing history removes activity records and leaves the database files allocated for reuse.

## Credentials, backups, and upgrades

SQLite contains the Cloudflare API token and client keys **in plaintext**. Treat the database, WAL and all backups as credentials. The process keeps the data directory owner-only and the database files at mode 0600. If the data directory was created by Docker or restored by the operator, the process cannot always tighten its mode; it logs a warning and continues, so set the mode yourself. Keep the administrator password private wherever you set it: shell history, `.env` and any checked-in Compose file all count as secrets. Never run two bridge instances against the same database.

To back up, stop the bridge and copy the entire `./data` directory to protected storage. Back up the deployment configuration and administrator credentials separately or protect them equally. For example, using the same Compose options you used to start it:

```sh
umask 077
docker compose stop
sudo tar -czf bridge-backup.tgz data
sudo chmod 600 bridge-backup.tgz
docker compose start
```

To restore, stop the bridge, preserve the current data directory separately, and restore the archive into the deployment directory. The next start re-claims `data/` (UID/GID 10001, mode 0700) automatically, as long as the container is allowed to start as root. Clients, keys, Cloudflare connection and resource ownership are restored together. Activity and the ledger reflect the backup point; live Cloudflare may have changed since then.

### Earlier ownership ledger

This version does not import environment-based clients or credentials. If the admin UI reports an earlier ownership ledger, its records are preserved and configuration is blocked. Keep a backup of that directory. Use the previous bridge with its original deployment configuration or the Cloudflare dashboard to inventory and retire its resources. Then set aside the entire old directory and start this version with a fresh `./data`. Moving or deleting a ledger never deletes resources in Cloudflare.

## Operating limits

- Worker scripts run in Cloudflare and can call public endpoints. The bridge uploads small JavaScript modules without application bindings and disables workers.dev and preview URLs.
- A published tunnel hostname can target an HTTP(S) service reachable by the `cloudflared` connector, including loopback and private networks. Only grant tunnel access to clients trusted with that network reach. Treat connector tokens as secrets.
- Cloudflare and SQLite cannot commit a shared transaction. If a write or rollback reports a partial failure, review the named resource in Cloudflare before retrying. Back up before upgrades.

## Verification

```sh
./cloudflare-go.sh test ./...
./cloudflare-go.sh test -race ./...
./cloudflare-go.sh vet ./...
bash tests/docker/smoke.sh
```

For the layered-output runner (same containerised toolchain):

```sh
scripts/test.sh                       # full offline suite
scripts/test.sh -race                 # race gate
scripts/test.sh -run TestDNS          # filter, exactly as `go test -run`
scripts/test.sh --exact TestDNSSameTypeRecordsAllowed
scripts/test.sh --last                # reprint the newest summary
scripts/test.sh --full <test>         # one test's detail log
scripts/test.sh --prune --keep 5      # delete all but the 5 newest runs
```

It writes every detail into a per-run folder under `.test-artifacts/` and prints
only a short summary:

| File | Contents |
| --- | --- |
| `latest/summary.txt` | counts, elapsed time, first failures inline, run path |
| `latest/failures.txt` | every failure/error with test identity and `file:line` |
| `latest/detail/<suite>/<test>.log` | each test's own output and notes |
| `latest/raw.log` | the engine's complete unfiltered `go test -v` output |
| `latest/meta.txt`, `latest/tests.txt` | run metadata; per-test status |
| `history.tsv` | append-only ledger, one row per run |

`latest` links to the newest run; runs are retained by default. **When something
fails, read the run folder — do not re-run to see more.** A test that dies
mid-run is reported as `ERROR` against its own source line, never as a pass.
See [docs/testing-performance.md](docs/testing-performance.md) for the measured
baseline and [docs/decisions.md](docs/decisions.md) for why the runner looks
the way it does.

The Go suite uses a mock Cloudflare server. The Docker smoke test uses disposable containers and storage. Follow the [live acceptance guide](tests/live/README.md) for live API and Cloudflare checks before release.

## Contributing

Bug reports and focused changes are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md)
first — it covers the pinned Go toolchain, the hermetic-test rule, the generated
OpenAPI document, and the release/tag procedure. Report suspected
vulnerabilities privately per [SECURITY.md](SECURITY.md), never in a public issue.

## License

[MIT](LICENSE). Third-party components that ship in the release image are listed
in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
