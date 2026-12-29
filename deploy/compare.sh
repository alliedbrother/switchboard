#!/usr/bin/env bash
# Proves the Docker hub serves the same inbox as the native hub: both read one
# GreenMail test mailbox; their conversation lists and a search are compared.
# Usage: deploy/compare.sh <go-binary-dir-with-go> <out-dir>
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=${1:?output dir}; mkdir -p "$OUT"
WORK=$(mktemp -d); NATIVE_PID=""
cleanup() { [ -n "$NATIVE_PID" ] && kill "$NATIVE_PID" 2>/dev/null || true; docker compose -f deploy/compose.demo.yml down -v >/dev/null 2>&1 || true; rm -rf "$WORK"; }
trap cleanup EXIT

docker compose -f deploy/compose.demo.yml up -d --build >/dev/null 2>&1
python3 deploy/seed_mail.py

(cd hub && CGO_ENABLED=0 go build -o "$WORK/hub" ./cmd/switchboard-hub)
mkdir "$WORK/data"
cat > "$WORK/hub.json" <<JSON
{"listen":"127.0.0.1:18444","data_dir":"$WORK/data","accounts":[{"name":"personal","addr":"127.0.0.1:3143","security":"none","user":"sai","password_ref":"env:DEMO_IMAP_PASSWORD"}]}
JSON
DEMO_IMAP_PASSWORD=app-password-for-tests "$WORK/hub" serve -config "$WORK/hub.json" >"$OUT/native-hub.log" 2>&1 &
NATIVE_PID=$!
for u in 18443 18444; do for _ in $(seq 1 30); do curl -fs http://127.0.0.1:$u/healthz >/dev/null && break; sleep 1; done; done

pair() { # port admin-token -> device token
  local code
  code=$(curl -fs -X POST -H "Authorization: Bearer $2" http://127.0.0.1:$1/v1/pairing-codes | python3 -c 'import sys,json;print(json.load(sys.stdin)["code"])')
  curl -fs -X POST -d "{\"code\":\"$code\",\"device_name\":\"compare\"}" http://127.0.0.1:$1/v1/pair | python3 -c 'import sys,json;print(json.load(sys.stdin)["token"])'
}
DOCKER_ADMIN=$(docker compose -f deploy/compose.demo.yml exec -T hub cat /data/admin-token)
NATIVE_ADMIN=$(cat "$WORK/data/admin-token")
DT=$(pair 18443 "$DOCKER_ADMIN"); NT=$(pair 18444 "$NATIVE_ADMIN")
for p in 18443:$DT 18444:$NT; do curl -fs -X POST -H "Authorization: Bearer ${p#*:}" http://127.0.0.1:${p%%:*}/v1/sync >/dev/null; done

# Conversation ids of mail without a Message-ID depend on the server's UIDVALIDITY, so ids are dropped before comparing.
norm() { python3 -c '
import sys,json
d=json.load(sys.stdin)
def strip(o):
    if isinstance(o,dict): return {k:strip(v) for k,v in o.items() if k!="id"}
    if isinstance(o,list): return [strip(x) for x in o]
    return o
print(json.dumps(strip(d),indent=1,sort_keys=True,ensure_ascii=False))'; }
for name in "conversations:/v1/conversations" "search-quokka:/v1/search?q=quokka" "search-garage:/v1/search?q=garage"; do
  f=${name%%:*}; path=${name#*:}
  curl -fs -H "Authorization: Bearer $DT" "http://127.0.0.1:18443$path" | norm > "$OUT/docker-$f.json"
  curl -fs -H "Authorization: Bearer $NT" "http://127.0.0.1:18444$path" | norm > "$OUT/native-$f.json"
  diff "$OUT/docker-$f.json" "$OUT/native-$f.json" && echo "same: $f ($(grep -c '"subject"' "$OUT/native-$f.json") conversations)"
done
