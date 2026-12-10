#!/usr/bin/env bash
# Clean-install smoke test: builds the image, runs it with the hardened
# flags from docker-compose.yml and a throwaway named volume as /data, and
# verifies health, auth, docs, scope denial, persistence across restart, and
# the zone/account binding refusal. A named volume stands in for the Compose
# ./data bind mount because rootless Docker cannot chown a bind mount to
# uid 10001 from inside a container (on a normal host, follow the README:
# `mkdir -p data && sudo chown 10001:10001 data`). The DNS-create check
# expects a 502 because the upstream token is fake.
set -eu

cd "$(dirname "$0")/../.."
PORT="${SMOKE_PORT:-18099}"
NAME="bridge-smoke-$$"
IMG="bridge-smoke:test"
TMP="$(mktemp -d)"
VOL="bridge-smoke-data-$$"

cleanup() {
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  docker volume rm -f "$VOL" >/dev/null 2>&1 || true
  rm -rf "$TMP"
}
trap cleanup EXIT

fail() { echo "SMOKE FAIL: $*" >&2; exit 1; }

echo "==> building image"
docker build -t "$IMG" . >/dev/null 2>"$TMP/build.log" || { cat "$TMP/build.log" >&2; fail "docker build failed"; }
docker volume create "$VOL" >/dev/null
docker run --rm -v "$VOL:/data" --user 0:0 --entrypoint sh "$IMG" -c 'chown 10001:10001 /data' >/dev/null

KEY_A='aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
KEY_B='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'

echo "==> starting container"
docker run -d --name "$NAME" \
  -p "127.0.0.1:$PORT:8080" \
  -v "$VOL:/data" \
  --read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges:true \
  -e CF_API_TOKEN='smoke-test-token-0123456789abcdef' \
  -e CF_ACCOUNT_ID='smokeaccount' \
  -e CF_ZONE_ID='smokezone' \
  -e CF_ZONE_NAME='example.com' \
  -e "BRIDGE_CLIENT_HERMES={\"key\":\"$KEY_A\",\"scope\":\"hermes.example.com\",\"descendants\":true,\"permissions\":[\"dns\",\"workers\",\"tunnels\",\"email\"]}" \
  -e "BRIDGE_CLIENT_MAIL={\"key\":\"$KEY_B\",\"scope\":\"mail.example.com\",\"descendants\":false,\"permissions\":[\"dns\"]}" \
  "$IMG" >/dev/null

wait_health() {
  for _ in $(seq 1 40); do
    if curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then return 0; fi
    sleep 0.5
  done
  docker logs "$NAME" >&2 || true
  fail "healthz did not come up"
}
wait_health
echo "==> healthz ok"

code=$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/api/v1/me")
[ "$code" = "401" ] || fail "unauthenticated /me returned $code, want 401"

me=$(curl -fsS -H "Authorization: Bearer $KEY_A" "http://127.0.0.1:$PORT/api/v1/me")
echo "$me" | grep -q 'hermes.example.com' || fail "/me did not return client scope: $me"

docker exec "$NAME" /usr/local/bin/bridge --healthcheck || fail "--healthcheck subcommand failed"

curl -fsS "http://127.0.0.1:$PORT/openapi.json" | grep -q '/api/v1/dns' || fail "openapi.json missing dns paths"
curl -fsS "http://127.0.0.1:$PORT/docs" | grep -qi 'cloudflare' || fail "/docs did not serve"

code=$(curl -sS -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:$PORT/api/v1/dns" \
  -H "Authorization: Bearer $KEY_A" -H 'Content-Type: application/json' \
  -d '{"name":"app.mail.example.com","type":"A","content":"192.0.2.1"}')
[ "$code" = "403" ] || fail "out-of-scope DNS create returned $code, want 403"

code=$(curl -sS -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:$PORT/api/v1/dns" \
  -H "Authorization: Bearer $KEY_A" -H 'Content-Type: application/json' \
  -d '{"name":"app.hermes.example.com","type":"A","content":"192.0.2.1"}')
[ "$code" = "502" ] || fail "in-scope DNS create with fake token returned $code, want 502 from upstream"

docker exec "$NAME" test -f /data/bridge.db || fail "bridge.db was not created in the data dir"
mode=$(docker exec "$NAME" stat -c '%a' /data/bridge.db)
[ "$mode" = "600" ] || fail "bridge.db mode is $mode, want 600"

echo "==> restarting container (persistence)"
docker restart "$NAME" >/dev/null
wait_health
curl -fsS -H "Authorization: Bearer $KEY_B" "http://127.0.0.1:$PORT/api/v1/me" | grep -q 'mail.example.com' \
  || fail "/me failed after restart"

echo "==> instance binding refusal"
docker rm -f "$NAME" >/dev/null
if timeout 20 docker run --rm \
  -v "$VOL:/data" \
  -e CF_API_TOKEN='smoke-test-token-0123456789abcdef' \
  -e CF_ACCOUNT_ID='otheraccount' \
  -e CF_ZONE_ID='otherzone' \
  -e CF_ZONE_NAME='example.com' \
  -e "BRIDGE_CLIENT_HERMES={\"key\":\"$KEY_A\",\"scope\":\"hermes.example.com\",\"descendants\":true,\"permissions\":[\"dns\"]}" \
  "$IMG" >"$TMP/bind.out" 2>&1; then
  fail "container started against a database bound to a different zone/account"
fi
grep -q 'bound to zone' "$TMP/bind.out" || fail "binding refusal message missing: $(cat "$TMP/bind.out")"

echo "SMOKE PASS"
