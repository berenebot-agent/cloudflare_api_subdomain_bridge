#!/usr/bin/env python3
"""Opt-in live acceptance checks for the Cloudflare Subdomain Bridge.

This script talks to a *real* bridge backed by a *real* (disposable)
Cloudflare zone. It never runs in CI and refuses to run unless every guard
below is satisfied. It creates uniquely named resources, attempts the
cross-client / cross-module attacks from the release checklist, and cleans
up everything it created.

Read tests/live/README.md before running this. Summary of guards:

  * BRIDGE_LIVE_ACCEPTANCE=1 must be set explicitly.
  * LIVE_ZONE_NAME must equal LIVE_ZONE_CONFIRM (type the zone twice).
  * Three client keys must be present and their /me scopes/permissions must
    match the expected test identities (A: all modules under scope A,
    B: all modules under a disjoint scope B, C: dns-only exact-host).
  * Client keys and the tunnel connector token are never printed (the token
    is printed only if you explicitly set PRINT_TUNNEL_TOKEN=1).

Behavioural checks (real DNS resolution, HTTP through a Worker or tunnel)
are off unless you set the matching CHECK_* flag, because they need extra
operator setup (public DNS propagation, a running cloudflared, TLS).
"""

import json
import os
import secrets
import socket
import sys
import time
import urllib.error
import urllib.request

BASE = os.environ.get("BRIDGE_URL", "http://127.0.0.1:8080").rstrip("/")
RESULTS = []
CLEANUP = {"dns": [], "workers": [], "routes": [], "emails": [], "tunnels": []}
SCRIPT_V1 = 'export default { async fetch() { return new Response("bridge-live-ok"); } }'
SCRIPT_V2 = 'export default { async fetch() { return new Response("bridge-live-ok-v2"); } }'


def record(name, ok, detail=""):
    RESULTS.append((name, ok, detail))
    print(f"{'PASS' if ok else 'FAIL'}  {name}" + (f"  ({detail})" if detail and not ok else ""))


def skip(name, why):
    RESULTS.append((name, None, why))
    print(f"SKIP  {name}  ({why})")


def call(method, path, key=None, body=None):
    data = json.dumps(body).encode() if body is not None else None
    headers = {"Accept": "application/json"}
    if key:
        headers["Authorization"] = "Bearer " + key
    if data is not None:
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(BASE + path, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return r.status, _parse(r.read().decode())
    except urllib.error.HTTPError as e:
        return e.code, _parse(e.read().decode())
    except Exception as e:  # connection refused, DNS, timeout...
        return 0, f"{type(e).__name__}: {e}"


def _parse(text):
    try:
        return json.loads(text)
    except Exception:
        return text


def expect(name, status, wanted):
    if isinstance(wanted, int):
        wanted = {wanted}
    ok = status in wanted
    record(name, ok, f"got HTTP {status}")
    return ok


def me(key):
    status, body = call("GET", "/api/v1/me", key)
    if status != 200 or not isinstance(body, dict):
        return None
    return body


def main():
    if os.environ.get("BRIDGE_LIVE_ACCEPTANCE") != "1":
        print("Refusing to run: set BRIDGE_LIVE_ACCEPTANCE=1 after reading tests/live/README.md.")
        return 2
    zone = os.environ.get("LIVE_ZONE_NAME", "")
    if not zone or os.environ.get("LIVE_ZONE_CONFIRM", "") != zone:
        print("Refusing: LIVE_ZONE_NAME and LIVE_ZONE_CONFIRM must both name the disposable zone.")
        return 2
    keys = {n: os.environ.get(f"CLIENT_{n}_KEY", "") for n in "ABC"}
    missing = [n for n, k in keys.items() if not k]
    if missing:
        print(f"Refusing: missing client key env var(s): {', '.join('CLIENT_' + n + '_KEY' for n in missing)}")
        return 2

    a, b, c = me(keys["A"]), me(keys["B"]), me(keys["C"])
    if not a or not b or not c:
        print(f"Refusing: /api/v1/me failed against {BASE} (bridge down or bad keys).")
        return 2

    def scope_ok(body, descendants, perms):
        return (
            isinstance(body.get("scope"), str)
            and body["scope"].endswith("." + zone)
            and body["scope"] != zone
            and body.get("descendants") is descendants
            and set(body.get("permissions") or []) == set(perms)
        )

    all_perms = {"dns", "workers", "tunnels", "email"}
    problems = []
    if not scope_ok(a, True, all_perms):
        problems.append("A must have all permissions, descendants=true, scope under the test zone")
    if not scope_ok(b, True, all_perms):
        problems.append("B must have all permissions, descendants=true, scope under the test zone")
    if not scope_ok(c, False, {"dns"}):
        problems.append("C must be dns-only, descendants=false, scope under the test zone")
    if a["scope"] == b["scope"] or a["scope"] == c["scope"] or b["scope"] == c["scope"]:
        problems.append("A/B/C scopes must be distinct")
    if problems:
        print("Refusing (client identities do not match the test layout):")
        for p in problems:
            print("  -", p)
        return 2

    scope_a, scope_b, scope_c = a["scope"], b["scope"], c["scope"]
    sfx = secrets.token_hex(3)
    host_a = f"acc{sfx}.{scope_a}"
    host_b = f"b{sfx}.{scope_b}"
    ka, kb, kc = keys["A"], keys["B"], keys["C"]
    print(f"Live acceptance against zone {zone} via {BASE} (run id {sfx})")

    ids = {}

    # ---- restricted client C -------------------------------------------------
    def phase_restricted():
        expect("C: workers denied (403)", call("POST", "/api/v1/workers", kc, {"label": f"c{sfx}", "script": SCRIPT_V1})[0], 403)
        expect("C: tunnels denied (403)", call("POST", "/api/v1/tunnels", kc, {"name": f"c{sfx}"})[0], 403)
        expect("C: email denied (403)", call("POST", "/api/v1/email", kc, {"address": f"x@{scope_c}", "action": "drop"})[0], 403)
        expect("C: descendant hostname denied (403)", call("POST", "/api/v1/dns", kc, {"name": f"sub.{scope_c}", "type": "TXT", "content": f"bridge-live-{sfx}"})[0], 403)
        expect("C: other scope denied (403)", call("POST", "/api/v1/dns", kc, {"name": host_a, "type": "TXT", "content": f"bridge-live-{sfx}"})[0], 403)
        st, body = call("POST", "/api/v1/dns", kc, {"name": scope_c, "type": "TXT", "content": f"bridge-live-{sfx}"})
        expect("C: exact-host TXT created (201)", st, 201)
        if st == 201 and isinstance(body, dict) and body.get("id"):
            expect("C: exact-host TXT deleted (200)", call("DELETE", f"/api/v1/dns/{body['id']}", kc)[0], 200)

    # ---- DNS (A, with B as attacker) -----------------------------------------
    def phase_dns():
        st, body = call("POST", "/api/v1/dns", ka, {"name": host_a, "type": "A", "content": "192.0.2.50", "ttl": 1, "proxied": False})
        expect("DNS: A record created (201)", st, 201)
        rid = body.get("id") if isinstance(body, dict) else None
        ids["dns_a"] = rid
        if rid:
            CLEANUP["dns"].append((ka, rid))
        st, body = call("GET", "/api/v1/dns", ka)
        expect("DNS: list (200) contains own record", st, 200)
        record("DNS: list contains own A record", isinstance(body, list) and any(r.get("id") == rid for r in body if isinstance(r, dict)))
        st, body = call("GET", "/api/v1/dns", kb)
        record("DNS: B list does not leak A's record", st == 200 and rid not in json.dumps(body), f"status {st}")
        if rid:
            expect("DNS: B get by id denied (403)", call("GET", f"/api/v1/dns/{rid}", kb)[0], 403)
            expect("DNS: B patch denied (403)", call("PATCH", f"/api/v1/dns/{rid}", kb, {"name": host_b, "type": "A", "content": "192.0.2.99"})[0], 403)
            expect("DNS: A patch into B scope denied (403)", call("PATCH", f"/api/v1/dns/{rid}", ka, {"name": host_b, "type": "A", "content": "192.0.2.99"})[0], 403)
            st, _ = call("PATCH", f"/api/v1/dns/{rid}", ka, {"name": host_a, "type": "A", "content": "192.0.2.51", "ttl": 1, "proxied": False})
            expect("DNS: A patch own record (200)", st, 200)
        # One record of each advertised type at its own unique hostname.
        type_cases = [
            ("AAAA", f"v6{sfx}.{scope_a}", "2001:db8::1", {}),
            ("TXT", f"txt{sfx}.{scope_a}", f"bridge-live-{sfx}", {}),
            ("MX", f"mx{sfx}.{scope_a}", f"mx{sfx}.{scope_a}", {"priority": 10}),
            ("CNAME", f"cn{sfx}.{scope_a}", f"target-{sfx}.example.net", {}),
        ]
        made = {}
        for rtype, name, content, extra in type_cases:
            payload = {"name": name, "type": rtype, "content": content, "ttl": 1, "proxied": False, **extra}
            st, body = call("POST", "/api/v1/dns", ka, payload)
            expect(f"DNS: {rtype} created (201)", st, 201)
            if st == 201 and isinstance(body, dict) and body.get("id"):
                made[rtype] = body["id"]
                CLEANUP["dns"].append((ka, body["id"]))
        expect("DNS: duplicate exact A rejected (409)", call("POST", "/api/v1/dns", ka, {"name": host_a, "type": "A", "content": "192.0.2.51"})[0], 409)
        expect("DNS: wildcard name rejected (403)", call("POST", "/api/v1/dns", ka, {"name": f"*.{scope_a}", "type": "A", "content": "192.0.2.52"})[0], 403)
        for rtype, rid2 in made.items():
            expect(f"DNS: {rtype} deleted (200)", call("DELETE", f"/api/v1/dns/{rid2}", ka)[0], 200)
            CLEANUP["dns"].remove((ka, rid2))
        # B's own record must be invisible/unpatchable by A.
        st, body = call("POST", "/api/v1/dns", kb, {"name": host_b, "type": "A", "content": "192.0.2.60", "ttl": 1, "proxied": False})
        expect("DNS: B own A created (201)", st, 201)
        if st == 201 and isinstance(body, dict) and body.get("id"):
            brid = body["id"]
            expect("DNS: A get B record denied (403)", call("GET", f"/api/v1/dns/{brid}", ka)[0], 403)
            expect("DNS: B delete own record (200)", call("DELETE", f"/api/v1/dns/{brid}", kb)[0], 200)
        if os.environ.get("CHECK_DNS_RESOLUTION") == "1":
            got = None
            for _ in range(10):
                try:
                    got = socket.gethostbyname(host_a)
                    break
                except Exception:
                    time.sleep(2)
            record("DNS: public resolution returns patched A", got == "192.0.2.51", f"got {got}")
        else:
            skip("DNS: public resolution", "set CHECK_DNS_RESOLUTION=1 to verify via a public resolver")

    # ---- Workers (A owner, B attacker) ----------------------------------------
    def phase_workers():
        label = f"acc{sfx}"
        st, body = call("POST", "/api/v1/workers", ka, {"label": label, "script": SCRIPT_V1})
        expect("Workers: create (201)", st, 201)
        wid = body.get("id") if isinstance(body, dict) else None
        ids["worker_a"] = wid
        if wid:
            CLEANUP["workers"].append((ka, wid))
        expect("Workers: duplicate label rejected (409)", call("POST", "/api/v1/workers", ka, {"label": label, "script": SCRIPT_V1})[0], 409)
        pre = os.environ.get("PREEXISTING_WORKER_LABEL", "")
        if pre:
            expect("Workers: pre-existing unmanaged Worker protected (409)", call("POST", "/api/v1/workers", ka, {"label": pre, "script": SCRIPT_V1})[0], 409)
        else:
            skip("Workers: pre-existing unmanaged Worker protection", "set PREEXISTING_WORKER_LABEL after pre-creating one in Cloudflare")
        st, body = call("POST", "/api/v1/workers", kb, {"label": f"accb{sfx}", "script": SCRIPT_V1})
        expect("Workers: B create own (201)", st, 201)
        if st == 201 and isinstance(body, dict) and body.get("id"):
            ids["worker_b"] = body["id"]
            CLEANUP["workers"].append((kb, body["id"]))
        if wid:
            expect("Workers: B update A's denied (404)", call("PUT", f"/api/v1/workers/{wid}", kb, {"script": SCRIPT_V2})[0], 404)
            expect("Workers: B delete A's denied (404)", call("DELETE", f"/api/v1/workers/{wid}", kb)[0], 404)
            expect("Workers: B route A's denied (404)", call("POST", f"/api/v1/workers/{wid}/routes", kb, {"hostname": scope_b})[0], 404)
            expect("Workers: A update own (200)", call("PUT", f"/api/v1/workers/{wid}", ka, {"script": SCRIPT_V2})[0], 200)
            expect("Workers: route to B hostname denied (403)", call("POST", f"/api/v1/workers/{wid}/routes", ka, {"hostname": scope_b})[0], 403)
            # Proxied placeholder DNS at the scope host so the route has a target.
            created_dns = False
            _, lst = call("GET", "/api/v1/dns", ka)
            if isinstance(lst, list) and not any(r.get("name") == scope_a for r in lst if isinstance(r, dict)):
                st2, body2 = call("POST", "/api/v1/dns", ka, {"name": scope_a, "type": "A", "content": "192.0.2.1", "ttl": 1, "proxied": True})
                expect("Workers: proxied DNS for route created (201)", st2, 201)
                if st2 == 201 and isinstance(body2, dict) and body2.get("id"):
                    CLEANUP["dns"].append((ka, body2["id"]))
                    created_dns = True
            else:
                skip("Workers: proxied DNS for route", f"{scope_a} already has DNS records; route HTTP check needs a clean scope host")
            st, body = call("POST", f"/api/v1/workers/{wid}/routes", ka, {"hostname": scope_a})
            expect("Workers: route created (201)", st, 201)
            rid = body.get("id") if isinstance(body, dict) else None
            if rid:
                CLEANUP["routes"].append((ka, rid))
            expect("Workers: duplicate route rejected (409)", call("POST", f"/api/v1/workers/{wid}/routes", ka, {"hostname": scope_a})[0], {409, 502})
            if rid:
                expect("Workers: B delete A's route denied (404)", call("DELETE", f"/api/v1/workers/routes/{rid}", kb)[0], 404)
            expect("Workers: delete with live route rejected (409)", call("DELETE", f"/api/v1/workers/{wid}", ka)[0], 409)
            if os.environ.get("CHECK_WORKER_HTTP") == "1" and created_dns:
                ok, detail = http_text(f"https://{scope_a}/", "bridge-live-ok-v2")
                record("Workers: HTTP through route returns updated script", ok, detail)
            else:
                skip("Workers: HTTP through route", "set CHECK_WORKER_HTTP=1 (needs the proxied DNS this run created + TLS coverage for the scope host)")
            if rid:
                expect("Workers: route deleted (200)", call("DELETE", f"/api/v1/workers/routes/{rid}", ka)[0], 200)
                CLEANUP["routes"].remove((ka, rid))

    # ---- Email (A owner, B attacker, workers from previous phase) -------------
    def phase_email():
        if os.environ.get("SKIP_EMAIL") == "1":
            skip("Email: whole phase", "SKIP_EMAIL=1")
            return
        addr = f"acc{sfx}@{scope_a}"
        st, body = call("POST", "/api/v1/email", ka, {"address": addr, "action": "drop"})
        expect("Email: drop rule created (201)", st, 201)
        rid = body.get("id") if isinstance(body, dict) else None
        if rid:
            CLEANUP["emails"].append((ka, rid))
        expect("Email: duplicate address rejected (409)", call("POST", "/api/v1/email", ka, {"address": addr, "action": "drop"})[0], 409)
        expect("Email: wildcard local part rejected (400)", call("POST", "/api/v1/email", ka, {"address": f"*@{scope_a}", "action": "drop"})[0], 400)
        expect("Email: B-scope address denied (403)", call("POST", "/api/v1/email", ka, {"address": f"acc@{scope_b}", "action": "drop"})[0], 403)
        if ids.get("worker_b"):
            expect("Email: rule to B's Worker denied (403)", call("POST", "/api/v1/email", ka, {"address": f"w{sfx}@{scope_a}", "action": "worker", "destination": ids["worker_b"]})[0], 403)
        if ids.get("worker_a"):
            st, body = call("POST", "/api/v1/email", ka, {"address": f"w{sfx}@{scope_a}", "action": "worker", "destination": ids["worker_a"]})
            expect("Email: rule to own Worker created (201)", st, 201)
            if st == 201 and isinstance(body, dict) and body.get("id"):
                expect("Email: own-Worker rule deleted (200)", call("DELETE", f"/api/v1/email/{body['id']}", ka)[0], 200)
        fwd = os.environ.get("FORWARD_DESTINATION", "")
        if fwd:
            st, body = call("POST", "/api/v1/email", ka, {"address": f"fwd{sfx}@{scope_a}", "action": "forward", "destination": fwd})
            expect("Email: forward to verified destination (201)", st, 201)
            if st == 201 and isinstance(body, dict) and body.get("id"):
                CLEANUP["emails"].append((ka, body["id"]))
        else:
            skip("Email: forward action", "set FORWARD_DESTINATION to a Cloudflare-verified address")
        st, body = call("GET", "/api/v1/email", ka)
        record("Email: A list contains own rule", st == 200 and addr in json.dumps(body), f"status {st}")
        st, body = call("GET", "/api/v1/email", kb)
        record("Email: B list does not leak A's rule", st == 200 and addr not in json.dumps(body), f"status {st}")
        if rid:
            expect("Email: B delete A's rule denied (404)", call("DELETE", f"/api/v1/email/{rid}", kb)[0], 404)
            expect("Email: rule deleted (200)", call("DELETE", f"/api/v1/email/{rid}", ka)[0], 200)
            CLEANUP["emails"].remove((ka, rid))
            expect("Email: second delete is 404", call("DELETE", f"/api/v1/email/{rid}", ka)[0], 404)

    # ---- Tunnels (A owner, B attacker) -----------------------------------------
    def phase_tunnels():
        st, body = call("POST", "/api/v1/tunnels", ka, {"name": f"acc{sfx}"})
        expect("Tunnels: create (201)", st, 201)
        tid = body.get("id") if isinstance(body, dict) else None
        if not tid:
            return
        CLEANUP["tunnels"].append([ka, tid, []])
        record("Tunnels: B get denied (404)", call("GET", f"/api/v1/tunnels/{tid}", kb)[0] == 404)
        record("Tunnels: B token denied (404)", call("GET", f"/api/v1/tunnels/{tid}/token", kb)[0] == 404)
        st, body = call("GET", f"/api/v1/tunnels/{tid}/token", ka)
        tok = body.get("token") if isinstance(body, dict) else None
        record("Tunnels: owner token retrieved", st == 200 and isinstance(tok, str) and len(tok) > 0, f"status {st}")
        host = f"tun{sfx}.{scope_a}"
        origin = os.environ.get("TUNNEL_ORIGIN", "http://127.0.0.1:18080")
        expect("Tunnels: publish to B scope denied (403)", call("POST", f"/api/v1/tunnels/{tid}/hostnames", ka, {"hostname": f"x.{scope_b}", "service": origin})[0], 403)
        expect("Tunnels: non-http service rejected (400)", call("POST", f"/api/v1/tunnels/{tid}/hostnames", ka, {"hostname": host, "service": "file:///etc/passwd"})[0], 400)
        st, body = call("POST", f"/api/v1/tunnels/{tid}/hostnames", ka, {"hostname": host, "service": origin})
        expect("Tunnels: hostname published (201)", st, 201)
        dns_id = body.get("dns_id") if isinstance(body, dict) else None
        if st == 201:
            CLEANUP["tunnels"][-1][2].append(host)
        expect("Tunnels: duplicate publish rejected (409)", call("POST", f"/api/v1/tunnels/{tid}/hostnames", ka, {"hostname": host, "service": origin})[0], 409)
        if dns_id:
            expect("Tunnels: DNS API refuses tunnel record (409)", call("GET", f"/api/v1/dns/{dns_id}", ka)[0], 409)
            expect("Tunnels: DNS API refuses tunnel delete (409)", call("DELETE", f"/api/v1/dns/{dns_id}", ka)[0], 409)
        expect("Tunnels: B unpublish denied (404)", call("DELETE", f"/api/v1/tunnels/{tid}/hostnames/{host}", kb)[0], 404)
        expect("Tunnels: delete with published hostname rejected (409)", call("DELETE", f"/api/v1/tunnels/{tid}", ka)[0], 409)
        if os.environ.get("CHECK_TUNNEL_HTTP") == "1":
            if os.environ.get("PRINT_TUNNEL_TOKEN") == "1" and tok:
                print(f"TUNNEL TOKEN (treat as secret): {tok}")
                print("Run cloudflared on the origin host with this token, then press Enter.")
            else:
                print("Start cloudflared with this tunnel's token (fetch it via the API yourself), then press Enter.")
            if sys.stdin.isatty():
                sys.stdin.readline()
                ok, detail = http_text(f"https://{host}/", None)
                record("Tunnels: HTTP through tunnel responds", ok, detail)
            else:
                skip("Tunnels: HTTP through tunnel", "stdin is not a TTY")
        else:
            skip("Tunnels: HTTP through tunnel", "set CHECK_TUNNEL_HTTP=1 and run cloudflared with TUNNEL_ORIGIN")
        expect("Tunnels: hostname unpublished (200)", call("DELETE", f"/api/v1/tunnels/{tid}/hostnames/{host}", ka)[0], 200)
        CLEANUP["tunnels"][-1][2].remove(host) if host in CLEANUP["tunnels"][-1][2] else None
        expect("Tunnels: tunnel deleted (200)", call("DELETE", f"/api/v1/tunnels/{tid}", ka)[0], 200)
        CLEANUP["tunnels"].remove([ka, tid, []])

    def http_text(url, needle):
        try:
            with urllib.request.urlopen(url, timeout=20) as r:
                text = r.read().decode(errors="replace")
            return (needle is None or needle in text), f"status ok, body[:80]={text[:80]!r}"
        except Exception as e:
            return False, f"{type(e).__name__}: {e}"

    for name, fn in [
        ("restricted client", phase_restricted),
        ("dns", phase_dns),
        ("workers", phase_workers),
        ("email", phase_email),
        ("tunnels", phase_tunnels),
    ]:
        try:
            fn()
        except Exception as e:
            record(f"{name} phase completed", False, f"{type(e).__name__}: {e}")

    # ---- cleanup (reverse dependency order) ------------------------------------
    leftovers = []
    for key, rid in CLEANUP["emails"]:
        st, _ = call("DELETE", f"/api/v1/email/{rid}", key)
        if st not in (200, 404):
            leftovers.append(f"email rule {rid} (HTTP {st})")
    for key, rid in CLEANUP["routes"]:
        st, _ = call("DELETE", f"/api/v1/workers/routes/{rid}", key)
        if st not in (200, 404):
            leftovers.append(f"worker route {rid} (HTTP {st})")
    for key, wid in CLEANUP["workers"]:
        st, _ = call("DELETE", f"/api/v1/workers/{wid}", key)
        if st not in (200, 404):
            leftovers.append(f"worker {wid} (HTTP {st})")
    for key, tid, hosts in CLEANUP["tunnels"]:
        for h in hosts:
            call("DELETE", f"/api/v1/tunnels/{tid}/hostnames/{h}", key)
        st, _ = call("DELETE", f"/api/v1/tunnels/{tid}", key)
        if st not in (200, 404):
            leftovers.append(f"tunnel {tid} (HTTP {st})")
    for key, rid in CLEANUP["dns"]:
        st, _ = call("DELETE", f"/api/v1/dns/{rid}", key)
        if st not in (200, 404):
            leftovers.append(f"dns record {rid} (HTTP {st})")
    record("Cleanup: all created resources removed", not leftovers, "; ".join(leftovers))

    passed = sum(1 for _, ok, _ in RESULTS if ok is True)
    failed = sum(1 for _, ok, _ in RESULTS if ok is False)
    skipped = sum(1 for _, ok, _ in RESULTS if ok is None)
    print(f"\n{passed} passed, {failed} failed, {skipped} skipped")
    print("LIVE ACCEPTANCE:", "PASS" if failed == 0 else "FAIL")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
