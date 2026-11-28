#!/bin/sh
set -eu
node /opt/agent-workflow/fixture/relay.mjs &
relay=$!
attempt=0
while [ ! -f /tmp/managed-fixture-relay-ready ]; do
  attempt=$((attempt + 1))
  if [ "$attempt" -gt 200 ] || ! kill -0 "$relay" 2>/dev/null; then
    kill "$relay" 2>/dev/null || true
    wait "$relay" || true
    exit 125
  fi
  sleep 0.01
done
# The original production guardian becomes PID 1 and enforces the actual
# ownership/mount/heartbeat/image checks. Namespace teardown also ends the relay.
exec /opt/agent-workflow/fixture/production-guardian "$@"
