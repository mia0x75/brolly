#!/usr/bin/env bash
# End-to-end smoke test for a Brolly release binary.
#
# The release binaries are built with CGO because the query log is stored in
# SQLite through the native driver (github.com/mattn/go-sqlite3). A binary
# that was built without CGO still starts, but the query log silently falls
# back to the console writer, so a plain "does it start" check is not enough.
#
# This script proves that the binary really talks to SQLite:
#
#   1. it starts the server with a query log target,
#   2. it logs in to the separate HTTPS management API,
#   3. it resolves a name that is answered from the custom DNS mapping, so no
#      external network is needed,
#   4. it reads the query log back through the API and fails when the entry
#      does not show up.
#
# Usage: scripts/smoke-test.sh <path-to-brolly-binary> | --image <image-reference>
set -euo pipefail

BIN="${1:-}"
IMAGE=""
if [ "$BIN" = --image ]; then
  IMAGE="${2:?image reference required}"
  BIN="container"
fi
if [ -z "$BIN" ]; then
  echo "usage: $0 <path-to-brolly-binary> | --image <image-reference>" >&2
  exit 2
fi

case "$(uname -s)" in
  MINGW* | MSYS* | CYGWIN*) OS=windows ;;
  *) OS=unix ;;
esac

# Windows has no executable bit, so only the file itself is checked there.
if [ -n "$IMAGE" ]; then
  docker pull "$IMAGE"
elif [ "$OS" = "windows" ]; then
  if [ ! -f "$BIN" ]; then
    echo "smoke-test: $BIN is not a file" >&2
    exit 2
  fi
else
  if [ ! -x "$BIN" ]; then
    echo "smoke-test: $BIN is not an executable file" >&2
    exit 2
  fi
fi

HTTP_PORT=${SMOKE_HTTP_PORT:-14004}
ADMIN_PORT=${SMOKE_ADMIN_PORT:-14400}
DNS_PORT=${SMOKE_DNS_PORT:-15053}

WORKDIR=$(mktemp -d)
SERVER_PID=""
SERVER_WINPID=""
SERVER_LOG="$WORKDIR/server.log"
CONTAINER_NAME="brolly-smoke-$(basename "$WORKDIR")"

windows_server_pid() {
  # Native exec can change the Windows PID, so resolve the owned MSYS PID at use time.
  SERVER_WINPID=$(cat "/proc/$SERVER_PID/winpid" 2>/dev/null) || return 1
  [[ "$SERVER_WINPID" =~ ^[1-9][0-9]*$ ]]
}

cleanup() {
  if [ -n "$IMAGE" ]; then
    docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
  fi
  if [ -n "$SERVER_PID" ]; then
    if [ "$OS" = "windows" ] && windows_server_pid; then
      taskkill //PID "$SERVER_WINPID" //T //F >/dev/null 2>&1 || true
    else
      kill "$SERVER_PID" >/dev/null 2>&1 || true
    fi
  fi
  rm -rf "$WORKDIR"
}
trap cleanup EXIT

run_binary() {
  if [ -n "$IMAGE" ]; then
    # Match the host owner so auth can atomically rewrite the mounted 0600 config.
    exec docker run --rm -i --name "$CONTAINER_NAME" --network host \
      --user "$(id -u):$(id -g)" \
      --mount "type=bind,src=$WORKDIR,dst=$WORKDIR" "$IMAGE" "$@"
  else
    exec "$BIN" "$@"
  fi
}

DB="$WORKDIR/brolly.db"
CONFIG="$WORKDIR/config.yml"

# Native Windows binaries do not understand the MSYS paths, so hand them the
# Windows spelling of the same location.
if [ "$OS" = "windows" ] && command -v cygpath >/dev/null 2>&1; then
  DB=$(cygpath -m "$DB")
  CONFIG=$(cygpath -m "$CONFIG")
fi

# The upstream is never contacted: the custom DNS mapping answers the smoke
# query, but the resolver chain refuses to start without an upstream group.
cat >"$CONFIG" <<EOF
log:
  level: info
queryLog:
  type: sqlite
  target: '$DB'
  flushInterval: 1s
  batchSize: 1
ports:
  dns: 127.0.0.1:$DNS_PORT
  admin: 127.0.0.1:$ADMIN_PORT
  http: 127.0.0.1:$HTTP_PORT
upstreams:
  groups:
    default:
      - 127.0.0.1
  strategy: parallel_best
customDNS:
  mapping:
    smoke.test: 192.0.2.1
EOF

# Test-only credentials; the CLI must hash them and atomically write a 0600 config.
SMOKE_PASSWORD=test-only-smoke-password
printf '%s\n' "$SMOKE_PASSWORD" | run_binary auth --config "$CONFIG" --username admin --password-stdin

echo "smoke-test: starting $BIN"
run_binary serve --config "$CONFIG" >"$SERVER_LOG" 2>&1 &
SERVER_PID=$!

fail() {
  echo "smoke-test: FAILED - $1" >&2
  echo "--- server log ---" >&2
  cat "$SERVER_LOG" >&2 || true
  exit 1
}

# Git Bash's native process checks require the Windows PID rather than the MSYS PID.
server_running() {
  if [ "$OS" = "windows" ]; then
    windows_server_pid || return 1
    tasklist //FI "PID eq $SERVER_WINPID" //FO CSV //NH 2>/dev/null | grep -Fq "\"$SERVER_WINPID\""
  else
    kill -0 "$SERVER_PID" 2>/dev/null
  fi
}

# Wait for the HTTPS management API. A binary built without CGO starts as well, but its
# query log falls back to the console, so the server log is checked for that
# explicitly instead of relying on the API alone.
# -k is limited to this disposable smoke fixture's generated self-signed certificate.
ADMIN="https://127.0.0.1:$ADMIN_PORT"
API="$ADMIN/api/logs/query?limit=10"
READY=0
for _ in $(seq 1 60); do
  if grep -q "requires cgo to work" "$SERVER_LOG"; then
    fail "the binary was built without CGO, the SQLite query log is a stub"
  fi

  if grep -q "using console as fallback" "$SERVER_LOG"; then
    fail "the query log writer fell back to the console, SQLite is not usable"
  fi

  if curl -kfsS --max-time 5 "$ADMIN/api/login" >/dev/null 2>&1; then
    READY=1
    break
  fi

  if ! server_running; then
    fail "the server exited before the API became available"
  fi
  sleep 1
done

if [ "$READY" != 1 ]; then
  fail "the HTTPS management API did not become available on port $ADMIN_PORT"
fi

# POST /api/login is the only call that runs the Argon2id password check,
# which is deliberately slow and can exceed five seconds on the weaker
# shared CI runners, so the login gets its own, longer budget.
LOGIN=$(curl -kfsS --max-time 15 "$ADMIN/api/login" -H 'content-type: application/json' \
  --data "{\"username\":\"admin\",\"password\":\"$SMOKE_PASSWORD\"}") || fail "management login failed"
TOKEN=$(printf '%s' "$LOGIN" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
if [[ ! "$TOKEN" =~ ^[A-Za-z0-9_-]{43}$ ]]; then
  fail "management login did not return a valid token"
fi

COOKIE_JAR="$WORKDIR/cookies"
# Bash 3.2 misparses the escaped JSON quotes inside a nested test substitution.
LOGIN_STATUS=$(curl -ksS --max-time 15 "$ADMIN/api/login" \
  -H 'content-type: application/json' -H 'X-Brolly-Session: cookie' -H 'X-Brolly-CSRF: 1' \
  --data "{\"username\":\"admin\",\"password\":\"$SMOKE_PASSWORD\"}" \
  -c "$COOKIE_JAR" -D "$WORKDIR/login-headers" -o "$WORKDIR/login-body" -w '%{http_code}') ||
  fail "browser login request failed"
if [ "$LOGIN_STATUS" != 204 ]; then
  fail "browser login did not create a Cookie session"
fi
[ ! -s "$WORKDIR/login-body" ] || fail "browser login exposed a response body"
COOKIE_HEADER=$(grep -i '^set-cookie:' "$WORKDIR/login-headers" | tr -d '\r')
for ATTRIBUTE in '__Host-brolly_session=' 'Path=/' 'Secure' 'HttpOnly' 'SameSite=Strict'; do
  [[ "$COOKIE_HEADER" == *"$ATTRIBUTE"* ]] || fail "browser Cookie is missing $ATTRIBUTE"
done
if printf '%s' "$COOKIE_HEADER" | grep -Eqi 'Domain=|Expires=|Max-Age='; then
  fail "browser Cookie is not a host-only session Cookie"
fi
STATUS=$(curl -kfsS --max-time 5 "$ADMIN/api/login" -b "$COOKIE_JAR") || fail "browser status failed"
if [[ "$STATUS" != *'"enabled":true'* || "$STATUS" != *'"authenticated":true'* || "$STATUS" == *'"token"'* ]]; then
  fail "browser status did not return authentication booleans without credentials"
fi
curl -kfsS --max-time 5 "$API" -b "$COOKIE_JAR" >/dev/null || fail "Cookie API authentication failed"
if [ "$(curl -ksS --max-time 5 "$ADMIN/api/logout" -X POST -b "$COOKIE_JAR" -o /dev/null -w '%{http_code}')" != 403 ]; then
  fail "Cookie write without the CSRF header was allowed"
fi
if [ "$(curl -ksS --max-time 5 "$API" -b "$COOKIE_JAR" -H 'Authorization: Bearer MOCK_TOKEN' -o /dev/null -w '%{http_code}')" != 401 ]; then
  fail "invalid Bearer authorization fell back to the Cookie"
fi

# A placeholder embed can pass the API checks while shipping no usable dashboard.
curl -kfsS --max-time 5 "$ADMIN/" -b "$COOKIE_JAR" -D "$WORKDIR/dashboard-headers" -o "$WORKDIR/dashboard.html" ||
  fail "dashboard HTML is missing"
grep -qi '<html' "$WORKDIR/dashboard.html" || fail "dashboard response is not HTML"
# The policy must execute, and its per-response style nonce must never authorize scripts.
CSP=$(sed -n 's/^[Cc]ontent-[Ss]ecurity-[Pp]olicy: //p' "$WORKDIR/dashboard-headers" | tr -d '\r')
SCRIPT_POLICY=$(printf '%s' "$CSP" | tr ';' '\n' | sed -n 's/^ *script-src //p')
STYLE_POLICY=$(printf '%s' "$CSP" | tr ';' '\n' | sed -n 's/^ *style-src-elem //p')
[[ "$SCRIPT_POLICY" == *"'sha256-"* ]] || fail "dashboard scripts have no CSP hashes"
[[ "$SCRIPT_POLICY" != *unsafe-inline* && "$SCRIPT_POLICY" != *unsafe-eval* && "$SCRIPT_POLICY" != *nonce-* ]] ||
  fail "dashboard CSP permits untrusted script execution"
[[ "$CSP" == *"script-src-attr 'none'"* && "$STYLE_POLICY" != *unsafe-inline* ]] ||
  fail "dashboard CSP permits inline events or arbitrary style elements"
STYLE_NONCE=$(printf '%s' "$STYLE_POLICY" | sed -n "s/.*'nonce-\([^']*\)'.*/\1/p")
[ -n "$STYLE_NONCE" ] || fail "dashboard has no runtime style nonce"
grep -q "nonce=\"$STYLE_NONCE\"" "$WORKDIR/dashboard.html" || fail "dashboard style nonce does not match its CSP"
curl -kfsS --max-time 5 "$ADMIN/" -b "$COOKIE_JAR" -D "$WORKDIR/dashboard-second-headers" -o /dev/null ||
  fail "second dashboard request failed"
if grep -q "nonce-$STYLE_NONCE" "$WORKDIR/dashboard-second-headers"; then
  fail "dashboard reused its runtime style nonce"
fi
grep -oE 'src="/_next/static/[^"<> ]+\.js"' "$WORKDIR/dashboard.html" |
  cut -d '"' -f 2 | sort -u >"$WORKDIR/dashboard-scripts" || fail "dashboard has no JavaScript assets"
[ -s "$WORKDIR/dashboard-scripts" ] || fail "dashboard has no JavaScript assets"
while IFS= read -r ASSET; do
  CONTENT_TYPE=$(curl -kfsS --max-time 15 "$ADMIN$ASSET" -o "$WORKDIR/dashboard.js" -w '%{content_type}') ||
    fail "dashboard JavaScript is missing"
  case "$CONTENT_TYPE" in
    *javascript*) ;;
    *) fail "dashboard JavaScript has an invalid content type" ;;
  esac
  [ -s "$WORKDIR/dashboard.js" ] || fail "dashboard JavaScript is empty"
done <"$WORKDIR/dashboard-scripts"

if [ "$(curl -ksS --max-time 5 -o /dev/null -w '%{http_code}' "$API")" != 401 ]; then
  fail "management API allowed an unauthenticated request"
fi
if [ "$(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' "http://127.0.0.1:$HTTP_PORT/api/login")" != 404 ]; then
  fail "public DoH exposed the management login endpoint"
fi
if [ "$(curl -ksS --max-time 5 -o /dev/null -w '%{http_code}' "$ADMIN/dns-query" -H "Authorization: Bearer $TOKEN")" != 404 ]; then
  fail "management listener exposed the public DoH endpoint"
fi

# A DNS query for smoke.test, encoded as a DoH GET request. The wire format
# is a standard query for smoke.test/A with the recursion-desired flag set.
DNS_QUERY=$(
  printf '\000\000\001\000\000\001\000\000\000\000\000\000\005smoke\004test\000\000\001\000\001' |
    base64 | tr '+/' '-_' | tr -d '=\n'
)

DOH="http://127.0.0.1:$HTTP_PORT/dns-query?dns=$DNS_QUERY"
if ! curl -fsS --max-time 5 "$DOH" -H 'accept: application/dns-message' -o "$WORKDIR/answer.bin"; then
  fail "the DoH endpoint did not answer the smoke query"
fi

# The entry is flushed to SQLite on the next flush interval.
FOUND=0
for _ in $(seq 1 30); do
  BODY=$(curl -kfsS --max-time 5 "$API" -H "Authorization: Bearer $TOKEN" 2>/dev/null || true)
  case "$BODY" in
    *smoke.test*)
      FOUND=1
      break
      ;;
  esac
  sleep 1
done

if [ "$FOUND" != 1 ]; then
  fail "the query was not written to the SQLite query log"
fi

if [ "$(curl -ksS --max-time 5 "$ADMIN/api/logout" -X POST -b "$COOKIE_JAR" \
  -H 'X-Brolly-CSRF: 1' -D "$WORKDIR/logout-headers" -o /dev/null -w '%{http_code}')" != 204 ]; then
  fail "browser logout failed"
fi
if grep -qi '^set-cookie:' "$WORKDIR/logout-headers"; then
  fail "logout could overwrite a newer browser Cookie"
fi
if [ "$(curl -ksS --max-time 5 "$API" -b "$COOKIE_JAR" -o /dev/null -w '%{http_code}')" != 401 ]; then
  fail "browser logout did not revoke the session"
fi
curl -kfsS --max-time 5 "$API" -H "Authorization: Bearer $TOKEN" >/dev/null ||
  fail "browser logout revoked the independent CLI session"

echo "smoke-test: OK - dashboard CSP, Bearer/Cookie login, CSRF, logout, listener isolation, public DoH and SQLite query logging"
