#!/usr/bin/env bash
# Proves the Docker hub serves the same inbox as the native hub: both read one GreenMail test
# mailbox, and their conversations and searches are compared. It stops at the first mismatch.
# Usage: deploy/compare.sh <out-dir>     (needs Go and Docker on PATH)
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=${1:?usage: deploy/compare.sh <out-dir>}; mkdir -p "$OUT"
source deploy/lib.sh
register_cleanup

# Only the mail server runs while the mailbox is seeded and recorded, so neither hub can read (or flag) a
# message before the baseline is taken; the hubs start after it.
dc build hub >/dev/null 2>&1
dc up -d greenmail >/dev/null 2>&1
SMTP=$(hostport greenmail 3025); IMAP=$(hostport greenmail 3143)
wait_for "GreenMail" nc -z "${SMTP%:*}" "${SMTP#*:}"
python3 deploy/seed_mail.py "${SMTP%:*}" "${SMTP#*:}"
python3 deploy/observe_mail.py "${IMAP%:*}" "${IMAP#*:}" > "$OUT/mailbox-before.txt"
grep -q '^count 8$' "$OUT/mailbox-before.txt" || { echo "FAIL: the seeded mailbox does not hold 8 messages:" >&2; cat "$OUT/mailbox-before.txt" >&2; exit 1; }

dc up -d hub >/dev/null 2>&1
DOCKER_HUB="http://$(hostport hub 8443)"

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

# quokka appears only in the body of the cafe message; Saturday only in its subject. Each hit must be the one expected
# conversation, with a snippet that marks the word, on both hubs.
expect_hit() { # file word subject-fragment
  python3 - "$1" "$2" "$3" <<'PY'
import json, sys
path, word, subject = sys.argv[1:]
hits = json.load(open(path))["results"]
if len(hits) != 1: sys.exit("FAIL %s: want exactly one hit for %s, got %d" % (path, word, len(hits)))
h = hits[0]
if subject not in h["conversation"]["subject"]: sys.exit("FAIL %s: hit is %r, want a subject containing %r" % (path, h["conversation"]["subject"], subject))
if "[" + word + "]" not in h["snippet"]: sys.exit("FAIL %s: snippet %r does not mark %s" % (path, h["snippet"], word))
PY
}
for name in "conversations:/v1/conversations:6" "search-quokka:/v1/search?q=quokka:1" "search-saturday:/v1/search?q=Saturday:1" "search-pelican:/v1/search?q=pelican:1" "search-heron:/v1/search?q=heron:1"; do
  f=${name%%:*}; rest=${name#*:}; path=${rest%:*}; want=${rest##*:}
  curl -fs -H "Authorization: Bearer $DT" "$DOCKER_HUB$path" > "$OUT/docker-$f.raw.json"
  curl -fs -H "Authorization: Bearer $NT" "$NATIVE_HUB$path" > "$OUT/native-$f.raw.json"
  norm < "$OUT/docker-$f.raw.json" > "$OUT/docker-$f.json"
  norm < "$OUT/native-$f.raw.json" > "$OUT/native-$f.json"
  got=$(grep -c '"subject"' "$OUT/native-$f.json" || true)
  [ "$got" = "$want" ] || { echo "FAIL $f: expected $want conversations, native returned $got" >&2; exit 1; }
  diff "$OUT/docker-$f.json" "$OUT/native-$f.json" || { echo "FAIL $f: Docker and native differ" >&2; exit 1; }
  echo "same: $f ($got conversations)"
done
for side in docker native; do
  expect_hit "$OUT/$side-search-quokka.raw.json" quokka "meetup on Saturday"
  expect_hit "$OUT/$side-search-saturday.raw.json" Saturday "meetup on Saturday"
  # The large mail is found by its text part, and the mail after it was not lost.
  expect_hit "$OUT/$side-search-pelican.raw.json" pelican "Photos from the harbour"
  expect_hit "$OUT/$side-search-heron.raw.json" heron "After the photos"
done
echo "same: each word finds its one expected conversation, with a marked snippet, on both hubs (large attachment and the mail after it included)"

# At the boundary: no token is refused, and a query of only punctuation is a bad request, on both hubs.
for pair in "Docker:$DOCKER_HUB" "native:$NATIVE_HUB"; do
  who=${pair%%:*}; base=${pair#*:}
  code=$(curl -s -o /dev/null -w '%{http_code}' "$base/v1/conversations")
  [ "$code" = 401 ] || { echo "FAIL: $who hub answered $code to a request with no token, want 401" >&2; exit 1; }
  tok=$DT; [ "$who" = native ] && tok=$NT
  code=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $tok" "$base/v1/search?q=!!!")
  [ "$code" = 400 ] || { echo "FAIL: $who hub answered $code to q=!!!, want 400" >&2; exit 1; }
done
echo "same: both hubs refuse a missing token (401) and a punctuation-only query (400)"

# Ids are kept within each hub: every search hit must name a conversation the list returned, and the
# thread behind it must open.
for pair in "$DOCKER_HUB:$DT" "$NATIVE_HUB:$NT"; do
  base=${pair%:*}; tok=${pair##*:}
  ids=$(curl -fs -H "Authorization: Bearer $tok" "$base/v1/conversations" | python3 -c 'import sys,json;print(" ".join(c["id"] for c in json.load(sys.stdin)["conversations"]))')
  for word in quokka Saturday pelican heron; do
    hit=$(curl -fs -H "Authorization: Bearer $tok" "$base/v1/search?q=$word" | python3 -c 'import sys,json;print(json.load(sys.stdin)["results"][0]["conversation"]["id"])')
    case " $ids " in *" $hit "*) ;; *) echo "FAIL: the $word hit $hit is not in the conversation list of $base" >&2; exit 1;; esac
    curl -fs -H "Authorization: Bearer $tok" "$base/v1/conversations/$hit/messages" >/dev/null || { echo "FAIL: the $word thread $hit does not open on $base" >&2; exit 1; }
  done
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

# A container started without the mail password refuses to start, and says which variable is missing. It
# runs in the same run-owned project with its own data directory.
if out=$(dc run --rm -T --entrypoint sh hub -c '
  unset DEMO_IMAP_PASSWORD; mkdir -p /tmp/w && switchboard-hub keygen -out /tmp/w/master.key &&
  sed "s#\"/data\"#\"/tmp/w\"#; s#/data/master.key#/tmp/w/master.key#" /etc/switchboard/hub.json > /tmp/w.json &&
  switchboard-hub serve -config /tmp/w.json' 2>&1); then
  echo "FAIL missing credential: the container started without the mail password" >&2; exit 1
fi
echo "$out" > "$OUT/docker-missing-credential.txt"
grep -q "DEMO_IMAP_PASSWORD is not set" "$OUT/docker-missing-credential.txt" || { echo "FAIL missing credential: the container did not name the unset variable:" >&2; cat "$OUT/docker-missing-credential.txt" >&2; exit 1; }
echo "same: a container without the mail password names the unset variable"

# Both hubs only read: the GreenMail mailbox is exactly as it was before either of them synced.
python3 deploy/observe_mail.py "${IMAP%:*}" "${IMAP#*:}" > "$OUT/mailbox-after.txt"
diff "$OUT/mailbox-before.txt" "$OUT/mailbox-after.txt" || { echo "FAIL: the mailbox changed while the hubs read it" >&2; exit 1; }
! grep -q 'Seen' "$OUT/mailbox-after.txt" || { echo "FAIL: a hub marked mail as read" >&2; exit 1; }
echo "same: the mailbox is unchanged after both hubs read it (8 messages, none marked read)"

