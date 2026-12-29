#!/usr/bin/env bash
# Starts the demo stack, pairs a device, and prints the inbox and a search result.
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose -f deploy/compose.demo.yml up -d --build
trap 'docker compose -f deploy/compose.demo.yml down -v' EXIT
for _ in $(seq 1 30); do nc -z 127.0.0.1 3025 && break; sleep 1; done
python3 deploy/seed_mail.py
for _ in $(seq 1 30); do curl -fs http://127.0.0.1:18443/healthz >/dev/null && break; sleep 1; done
ADMIN=$(docker compose -f deploy/compose.demo.yml exec -T hub cat /data/admin-token)
CODE=$(curl -fs -X POST -H "Authorization: Bearer $ADMIN" http://127.0.0.1:18443/v1/pairing-codes | python3 -c 'import sys,json;print(json.load(sys.stdin)["code"])')
TOKEN=$(curl -fs -X POST -d "{\"code\":\"$CODE\",\"device_name\":\"demo\"}" http://127.0.0.1:18443/v1/pair | python3 -c 'import sys,json;print(json.load(sys.stdin)["token"])')
curl -fs -X POST -H "Authorization: Bearer $TOKEN" http://127.0.0.1:18443/v1/sync >/dev/null
echo "== conversations"; curl -fs -H "Authorization: Bearer $TOKEN" http://127.0.0.1:18443/v1/conversations
echo; echo "== search quokka"; curl -fs -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:18443/v1/search?q=quokka"
echo
