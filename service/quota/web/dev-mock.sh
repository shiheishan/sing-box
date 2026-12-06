#!/usr/bin/env bash
# Runs the portal app with hot reload against a local mock portal
# (../devserver_test.go): the real Go portal code with made-up data, so no
# sing-box server is needed. Needs Go and Node.js.
#
#   ./dev-mock.sh            # app on http://localhost:5173
#   QUOTA_DEV_ADDR=127.0.0.1:9090 ./dev-mock.sh
set -euo pipefail
cd "$(dirname "$0")"
addr="${QUOTA_DEV_ADDR:-127.0.0.1:8090}"

[ -d node_modules ] || npm ci

echo "Starting the mock portal on $addr (the first run compiles for a minute)..."
(cd ../../.. && QUOTA_DEV_ADDR="$addr" go test -tags quotadev ./service/quota -run '^TestDevServer$' -timeout 0 -count=1) &
mock=$!
trap 'kill $mock 2>/dev/null || true' EXIT

until curl -sf "http://$addr/quota/api/page" >/dev/null; do
  kill -0 $mock 2>/dev/null || { echo "The mock portal failed to start." >&2; exit 1; }
  sleep 1
done

QUOTA_PORTAL="http://$addr" npx vite "$@"
