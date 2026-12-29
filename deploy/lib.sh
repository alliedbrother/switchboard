# Shared helpers for demo.sh and compare.sh. Source it; do not run it.
# Every run owns a unique Compose project, and its cleanup is registered before anything starts.

RUN_ID="$$-$RANDOM"
PROJECT="switchboard-demo-$RUN_ID"
WORK=$(mktemp -d)
NATIVE_PID=""
dc() { docker compose -p "$PROJECT" -f deploy/compose.demo.yml "$@"; }
cleanup() {
  [ -n "$NATIVE_PID" ] && kill "$NATIVE_PID" 2>/dev/null || true
  dc down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
register_cleanup() { trap cleanup EXIT; trap 'exit 130' INT TERM; }

# hostport SERVICE PORT -> 127.0.0.1:<port Docker chose>
hostport() { dc port "$1" "$2" | head -1; }

wait_for() { # description command...
  local what=$1; shift
  for _ in $(seq 1 60); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done
  echo "timed out waiting for $what" >&2; return 1
}

# docker_pairing_code -> one-time code printed by the hub inside the container
docker_pairing_code() {
  dc exec -T hub switchboard-hub pair -config /etc/switchboard/hub.json | sed -n 's/.*code=\([A-Za-z0-9-]*\)$/\1/p' | head -1
}

# redeem BASE CODE NAME -> device token
redeem() {
  curl -fs -X POST -d "{\"code\":\"$2\",\"device_name\":\"$3\"}" "$1/v1/pair" | python3 -c 'import sys,json;print(json.load(sys.stdin)["token"])'
}
