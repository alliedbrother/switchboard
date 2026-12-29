#!/usr/bin/env bash
# Starts a disposable demo stack under its own Compose project, pairs a device, and prints
# the inbox and a search result. Usage: deploy/demo.sh   (run from anywhere)
set -euo pipefail
cd "$(dirname "$0")/.."
source deploy/lib.sh
register_cleanup
dc up -d --build >/dev/null
SMTP=$(hostport greenmail 3025); HUB="http://$(hostport hub 8443)"
wait_for "GreenMail" nc -z "${SMTP%:*}" "${SMTP#*:}"
python3 deploy/seed_mail.py "${SMTP%:*}" "${SMTP#*:}"
wait_for "the hub" curl -fs "$HUB/healthz"
TOKEN=$(redeem "$HUB" "$(docker_pairing_code)" demo)
curl -fs -X POST -H "Authorization: Bearer $TOKEN" "$HUB/v1/sync" >/dev/null
echo "== conversations"; curl -fs -H "Authorization: Bearer $TOKEN" "$HUB/v1/conversations"
echo; echo "== search quokka"; curl -fs -H "Authorization: Bearer $TOKEN" "$HUB/v1/search?q=quokka"
echo
