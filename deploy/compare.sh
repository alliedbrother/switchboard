#!/usr/bin/env bash
# Proves the Docker hub serves the same inbox as the native hub: both read one GreenMail test
# mailbox, and their conversations and searches are compared. It stops at the first mismatch.
# Usage: deploy/compare.sh <out-dir>     (needs Go and Docker on PATH)
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=${1:?usage: deploy/compare.sh <out-dir>}; mkdir -p "$OUT"
source deploy/lib.sh
register_cleanup

dc up -d --build >/dev/null 2>&1
SMTP=$(hostport greenmail 3025); IMAP=$(hostport greenmail 3143); DOCKER_HUB="http://$(hostport hub 8443)"
wait_for "GreenMail" nc -z "${SMTP%:*}" "${SMTP#*:}"
python3 deploy/seed_mail.py "${SMTP%:*}" "${SMTP#*:}"

(cd hub && CGO_ENABLED=0 go build -o "$WORK/hub" ./cmd/switchboard-hub)
NPORT=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
mkdir "$WORK/data"
"$WORK/hub" keygen -out "$WORK/master.key"
cat > "$WORK/hub.json" <<JSON
{"listen":"127.0.0.1:$NPORT","data_dir":"$WORK/data","master_key_file":"$WORK/master.key","allow_plaintext_secrets":true,
 "accounts":[{"name":"personal","addr":"$IMAP","security":"none","user":"sai","password_ref":"env:DEMO_IMAP_PASSWORD"}]}
JSON
NATIVE_HUB="http://127.0.0.1:$NPORT"
DEMO_IMAP_PASSWORD=app-password-for-tests "$WORK/hub" serve -config "$WORK/hub.json" >"$OUT/native-hub.log" 2>&1 &
NATIVE_PID=$!
wait_for "the Docker hub" curl -fs "$DOCKER_HUB/healthz"
wait_for "the native hub" curl -fs "$NATIVE_HUB/healthz"

DT=$(redeem "$DOCKER_HUB" "$(docker_pairing_code)" compare)
NCODE=$(DEMO_IMAP_PASSWORD=app-password-for-tests "$WORK/hub" pair -config "$WORK/hub.json" | sed -n 's/.*code=\([A-Za-z0-9-]*\)$/\1/p' | head -1)
NT=$(redeem "$NATIVE_HUB" "$NCODE" compare)
for p in "$DOCKER_HUB:$DT" "$NATIVE_HUB:$NT"; do curl -fs -X POST -H "Authorization: Bearer ${p##*:}" "${p%:*}/v1/sync" >/dev/null; done

# An account id and its conversation ids come from the IMAP address, which differs between a
# container and the host, so those are mapped to the position of the conversation; subjects,
# senders, counts, snippets and order must still match exactly.
norm() { python3 -c '
import sys,json
d=json.load(sys.stdin)
ids={}
def mask(o):
    if isinstance(o,dict): return {k:(ids.setdefault(v,"id%d"%len(ids)) if k in("id","account_id") and isinstance(v,str) else mask(v)) for k,v in o.items() if k not in("last_sync_at",)}
    if isinstance(o,list): return [mask(x) for x in o]
    return o
print(json.dumps(mask(d),indent=1,sort_keys=True,ensure_ascii=False))'; }

# quokka appears only in a message body; Saturday only in a subject.
for name in "conversations:/v1/conversations:4" "search-quokka:/v1/search?q=quokka:1" "search-saturday:/v1/search?q=Saturday:1"; do
  f=${name%%:*}; rest=${name#*:}; path=${rest%:*}; want=${rest##*:}
  curl -fs -H "Authorization: Bearer $DT" "$DOCKER_HUB$path" | norm > "$OUT/docker-$f.json"
  curl -fs -H "Authorization: Bearer $NT" "$NATIVE_HUB$path" | norm > "$OUT/native-$f.json"
  got=$(grep -c '"subject"' "$OUT/native-$f.json" || true)
  [ "$got" = "$want" ] || { echo "FAIL $f: expected $want conversations, native returned $got" >&2; exit 1; }
  diff "$OUT/docker-$f.json" "$OUT/native-$f.json" || { echo "FAIL $f: Docker and native differ" >&2; exit 1; }
  echo "same: $f ($got conversations)"
done

# Ids are kept within each hub: every search hit must name a conversation the list returned, and the
# thread behind it must open.
for pair in "$DOCKER_HUB:$DT" "$NATIVE_HUB:$NT"; do
  base=${pair%:*}; tok=${pair##*:}
  ids=$(curl -fs -H "Authorization: Bearer $tok" "$base/v1/conversations" | python3 -c 'import sys,json;print(" ".join(c["id"] for c in json.load(sys.stdin)["conversations"]))')
  hit=$(curl -fs -H "Authorization: Bearer $tok" "$base/v1/search?q=quokka" | python3 -c 'import sys,json;print(json.load(sys.stdin)["results"][0]["conversation"]["id"])')
  case " $ids " in *" $hit "*) ;; *) echo "FAIL: search hit $hit is not in the conversation list of $base" >&2; exit 1;; esac
  curl -fs -H "Authorization: Bearer $tok" "$base/v1/conversations/$hit/messages" >/dev/null || { echo "FAIL: thread $hit does not open on $base" >&2; exit 1; }
done
echo "same: search hits name listed conversations whose threads open"

# The Docker hub must report a rejected mail password as a login failure. A throwaway hub in the same
# image reads the same mailbox with a wrong password, in its own data directory.
if out=$(dc run --rm -T -e DEMO_IMAP_PASSWORD=wrong-password --entrypoint sh hub -c '
  mkdir -p /tmp/w && switchboard-hub keygen -out /tmp/w/master.key &&
  sed "s#\"/data\"#\"/tmp/w\"#; s#/data/master.key#/tmp/w/master.key#" /etc/switchboard/hub.json > /tmp/w.json &&
  switchboard-hub sync -config /tmp/w.json' 2>&1); then
  echo "FAIL wrong password: the Docker hub synced without complaint" >&2; exit 1
fi
echo "$out" > "$OUT/docker-wrong-password.txt"
grep -q "login rejected" "$OUT/docker-wrong-password.txt" || { echo "FAIL wrong password: output does not say the login was rejected:" >&2; cat "$OUT/docker-wrong-password.txt" >&2; exit 1; }
echo "same: Docker hub reports a wrong mail password as a rejected login"
