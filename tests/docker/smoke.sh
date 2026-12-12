#!/usr/bin/env bash
# Disposable clean-install and listener-isolation checks. No live Cloudflare.
set -eu
cd "$(dirname "$0")/../.."
NAME="bridge-smoke-$$"
IMG="bridge-smoke:test"
VOL="bridge-smoke-data-$$"
TMP=$(mktemp -d)
PASSWORD="smoke-local-password-$$"

cleanup() {
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  docker volume rm "$VOL" >/dev/null 2>&1 || true
  rm -rf "$TMP"
}
trap cleanup EXIT

fail() { echo "SMOKE FAIL: $*" >&2; exit 1; }
docker build -t "$IMG" .
docker volume create "$VOL" >/dev/null

start() {
  mode=$1
  volume=${2:-$VOL}
  admin_flags=()
  if [ "$mode" = dedicated ]; then
    admin_flags=(-e BRIDGE_ADMIN_PORT=8081 -p 127.0.0.1::8081)
  fi
  docker run -d --name "$NAME" -p 127.0.0.1::8080 -v "$volume:/data" \
    --read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges:true \
    -e BRIDGE_ADMIN_USERNAME=admin -e "BRIDGE_ADMIN_PASSWORD=$PASSWORD" \
    "${admin_flags[@]}" "$IMG" >/dev/null
  API="http://$(docker port "$NAME" 8080/tcp)"
  ADMIN=$API
  if [ "$mode" = dedicated ]; then ADMIN="http://$(docker port "$NAME" 8081/tcp)"; fi
  for _ in $(seq 1 40); do
    if curl -fsS "$API/healthz" >/dev/null 2>&1; then return 0; fi
    sleep 0.5
  done
  docker logs "$NAME" >&2
  fail "health check failed"
}

status() { curl -sS -o /dev/null -w '%{http_code}' "$@"; }

login() {
  curl -fsS -c "$TMP/cookies" -H "X-Bridge-Admin: login" -H "Content-Type: application/json" \
    -d "{\"username\":\"admin\",\"password\":\"$PASSWORD\"}" "$ADMIN/admin/api/login" |
    python3 -c 'import json, sys; x=json.load(sys.stdin); assert not x["configured"]; print(x["csrf"])'
}

start shared
curl -fsS "$ADMIN/admin" | grep -q 'Administrator sign in'
curl -fsS "$API/openapi.json" >"$TMP/openapi"
grep -q '/api/v1/dns' "$TMP/openapi"
curl -fsS "$API/docs" | grep -qi 'cloudflare'
docker exec "$NAME" /usr/local/bin/bridge --healthcheck
[ "$(status "$ADMIN/admin/api/settings/token")" = 401 ] || fail "anonymous secret endpoint"
CSRF=$(login)
[ "$(status -b "$TMP/cookies" "$API/api/v1/me")" = 401 ] || fail "admin session accepted by API"
[ "$(status -b "$TMP/cookies" -X POST "$ADMIN/admin/api/logout")" = 403 ] || fail "logout accepted without CSRF"
curl -fsS -b "$TMP/cookies" -H "X-Bridge-Admin: $CSRF" -X POST "$ADMIN/admin/api/logout" >/dev/null
[ "$(status -b "$TMP/cookies" "$ADMIN/admin/api/session")" = 401 ] || fail "session survived logout"
CSRF=$(login)
curl -fsS -b "$TMP/cookies" -H "X-Bridge-Admin: $CSRF" -H "Content-Type: application/json" \
  -X PUT -d '{"interval":0,"retention":7,"timezone":"Europe/London"}' "$ADMIN/admin/api/settings/preferences" >/dev/null
curl -fsS -b "$TMP/cookies" "$ADMIN/admin/api/settings" | grep -q '"timezone":"Europe/London"' || fail "timezone setting was not saved"
# Stat from the builder image: the distroless runtime image has no shell
# or coreutils of its own. The builder image is already pulled by the
# docker build above.
stats() { docker run --rm -v "$VOL:/data" golang:1.26-bookworm stat -c %a "/data/$1"; }
[ "$(stats .)" = 700 ] || fail "data directory permissions"
[ "$(stats bridge.db)" = 600 ] || fail "database permissions"

docker rm -f "$NAME" >/dev/null
start dedicated
[ "$(status "$API/admin")" = 404 ] || fail "admin UI exposed on main port"
[ "$(status "$API/admin/api/settings")" = 404 ] || fail "admin API exposed on main port"
[ "$(status "$ADMIN/api/v1/me")" = 404 ] || fail "client API exposed on admin port"
[ "$(status -b "$TMP/cookies" "$ADMIN/admin/api/session")" = 401 ] || fail "session survived restart"
CSRF=$(login)
curl -fsS -b "$TMP/cookies" "$ADMIN/admin/api/settings" | python3 -c \
  'import json, sys; x=json.load(sys.stdin); assert x["settings"]["interval"] == 0; assert x["settings"]["retention"] == 7; assert x["settings"]["timezone"] == "Europe/London"'

docker rm -f "$NAME" >/dev/null
# A bind mount the container cannot write (Docker creates ./data as root) is
# rejected with an actionable message instead of a bare chmod/permission error.
mkdir -m 0700 "$TMP/bind"
set +e
out=$(docker run --rm --user 65534:65534 -v "$TMP/bind:/data" \
  --read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges:true \
  -e BRIDGE_ADMIN_USERNAME=admin -e "BRIDGE_ADMIN_PASSWORD=$PASSWORD" "$IMG" 2>&1)
set -e
case "$out" in
  *"cannot write to data directory /data"*) ;;
  *) printf '%s\n' "$out" >&2; fail "unwritable data directory was not reported clearly" ;;
esac
case "$out" in
  *"chmod /data: operation not permitted"*) fail "raw chmod error surfaced" ;;
esac

echo "SMOKE PASS"
