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
  docker rm -f "$NAME" "$NAME-bind" >/dev/null 2>&1 || true
  docker volume rm "$VOL" >/dev/null 2>&1 || true
  # The bind-mount fixture is handed to UID 10001, so root is needed to
  # remove it; otherwise it is left behind rather than failing the run.
  rm -rf "$TMP" 2>/dev/null || sudo -n rm -rf "$TMP" 2>/dev/null || true
}
trap cleanup EXIT

fail() { echo "SMOKE FAIL: $*" >&2; exit 1; }
docker build -t "$IMG" .
docker volume create "$VOL" >/dev/null

CAPS=(--cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add CHOWN \
  --cap-add DAC_OVERRIDE --cap-add FOWNER)
start() {
  mode=$1
  volume=${2:-$VOL}
  admin_flags=()
  if [ "$mode" = dedicated ]; then
    admin_flags=(-e BRIDGE_ADMIN_PORT=8081 -p 127.0.0.1::8081)
  fi
  docker run -d --name "$NAME" -p 127.0.0.1::8080 -v "$volume:/data" \
    --read-only --tmpfs /tmp "${CAPS[@]}" --security-opt no-new-privileges:true \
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
# The entrypoint starts as root only to claim the data directory; the image
# must not pin USER 10001 or it cannot drop down to it.
[ "$(docker inspect -f '{{.Config.User}}' "$NAME")" = "10001:10001" ] && fail "image pins USER 10001; the entrypoint cannot chown"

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
# A bind mount Docker creates as root-owned (docker compose creates ./data as
# root) must be claimed by the root entrypoint and handed to 10001, so the
# first start works without any manual chown.
mkdir -m 0700 "$TMP/bind"
start_bind() {
  docker run -d --name "$NAME-bind" -v "$TMP/bind:/data" --read-only --tmpfs /tmp \
    "$@" --security-opt no-new-privileges:true \
    -e BRIDGE_ADMIN_USERNAME=admin -e "BRIDGE_ADMIN_PASSWORD=$PASSWORD" "$IMG" >/dev/null
}
bind_out=
start_bind "${CAPS[@]}"
for _ in $(seq 1 40); do
  bind_out=$(docker logs "$NAME-bind" 2>&1)
  case "$bind_out" in *"listening on"*) break ;; esac
  if [ "$(docker inspect -f '{{.State.Running}}' "$NAME-bind")" != true ]; then break; fi
  sleep 0.5
done
case "$bind_out" in
  *"listening on"*) ;;
  *) printf '%s\n' "$bind_out" >&2; fail "root-owned bind mount was not adopted" ;;
esac
docker rm -f "$NAME-bind" >/dev/null
[ "$(stat -c %u "$TMP/bind")" = 10001 ] || fail "bind mount not handed to uid 10001"

# Without CAP_SETUID the drop is impossible: that must be reported, not
# silently ignored (which would start the bridge as root).
set +e
out=$(docker run --rm -v "$TMP/bind:/data" --read-only --tmpfs /tmp --cap-drop ALL \
  --security-opt no-new-privileges:true \
  -e BRIDGE_ADMIN_USERNAME=admin -e "BRIDGE_ADMIN_PASSWORD=$PASSWORD" "$IMG" 2>&1)
set -e
case "$out" in
  *"cannot drop privileges"*) ;;
  *) printf '%s\n' "$out" >&2; fail "missing CAP_SETUID was not reported" ;;
esac

echo "SMOKE PASS"
