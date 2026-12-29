# Switchboard

One inbox for all your messages, run by a hub you control. This repository holds piece 1: the hub and the Mac inbox.

| Part | Where | Licence |
| --- | --- | --- |
| Hub (Go, SQLite with FTS5, read-only IMAP, HTTP API, pairing) | `hub/` | AGPL-3.0-or-later |
| SwitchboardKit and the Mac app (Swift) | `apps/` | Apache-2.0 |
| API contract (OpenAPI 3.1) | `api/openapi.yaml` | AGPL-3.0-or-later |

## Run the hub

```sh
cd hub
go build -o switchboard-hub ./cmd/switchboard-hub
sudo install -d -m 700 /etc/switchboard /var/lib/switchboard      # owned by the account that runs the hub
./switchboard-hub keygen -out /etc/switchboard/master.key         # the vault's master key, mode 0600
cp ../deploy/hub.native.example.json /etc/switchboard/hub.json    # edit public_url and paths
./switchboard-hub serve -config /etc/switchboard/hub.json
./switchboard-hub pair  -config /etc/switchboard/hub.json -qr pairing.png   # QR code plus a one-time link
```

Mailboxes are added from the Mac app (Accounts). The hub keeps each mailbox password in an encrypted vault
(`secrets.enc`, AES-256-GCM) that only the master key file opens; the key file must be mode 0600. Back the key up
separately from the data. The admin token lives in the vault too, never in a plain file.

Other ways to give a password, for seeded accounts in `hub.json` (`password_ref`): `vault:NAME` (set with
`echo -n "$PW" | switchboard-hub secret NAME -config hub.json`) or `keychain:SERVICE/ACCOUNT` on macOS. `env:NAME` and
`file:PATH` hold plaintext and are refused unless `"allow_plaintext_secrets": true`; use them only for disposable
setups. The IMAP connection is read-only: folders are opened with EXAMINE and bodies fetched with BODY.PEEK, so
Switchboard never changes your mailbox. A mailbox that rejects the login is reported as a rejected login, not as an
empty inbox, and `switchboard-hub sync` exits non-zero in that case.

Devices: `switchboard-hub devices` lists paired devices and `switchboard-hub revoke ID` removes one at once. The
Mac app's “Revoke this Mac at the hub” does the same from the device. “Forget on this Mac” only deletes the local
pairing.

Move or back up a hub with `SWITCHBOARD_EXPORT_PASSPHRASE=… switchboard-hub export hub.sbx` and `import hub.sbx` on
the new hub (passphrase of at least 8 characters). The archive is encrypted and holds mailboxes, their passwords,
mail and sync positions; paired devices are not carried over, so pair again.

### Network

The hub serves HTTPS when `tls_cert` and `tls_key` are set. Without them it serves plain HTTP, which is for a
loopback, private-network or Tailscale address only. The Mac app refuses plain `http://` to any other address and
never follows a redirect with its credentials.

## Docker

```sh
docker build -t switchboard-hub hub
docker volume create switchboard-data
# The quick path keeps the master key in the data volume (the hub user, uid 10001, owns it):
docker run --rm -v switchboard-data:/data switchboard-hub keygen -out /data/master.key
# Publish on loopback or your Tailscale address, never on 0.0.0.0 over plain HTTP:
docker run -d --name switchboard -v switchboard-data:/data \
  -v "$PWD/deploy/hub.example.json:/etc/switchboard/hub.json:ro" \
  -p 127.0.0.1:8443:8443 switchboard-hub
docker exec switchboard switchboard-hub pair -config /etc/switchboard/hub.json
```

`deploy/hub.example.json` expects the key at `/data/master.key`. For production keep the key out of the data volume:
mount it as a read-only secret (mode 0600, readable by uid 10001) and point `master_key_file` at it, so a copy of the
volume alone cannot open the vault. Set `public_url` to the address your devices will use.

`deploy/demo.sh` starts a disposable GreenMail test mail server with sample mail beside the hub image under its own
Compose project, prints the inbox and a search result, and removes everything. `deploy/compare.sh DIR` also runs the
native hub, compares both, and checks that Docker rejects a wrong mail password. Neither uses a real account.

## Mac app

```sh
cd apps && swift run SwitchboardMac
```

Pair with the QR picture from `switchboard-hub pair -qr` (Choose QR picture…) or type the address and code. The
sidebar lists mailboxes, the middle pane the conversations and the right pane the thread; Accounts… adds or removes
a mailbox. The device token and hub address are kept as one Keychain item.

## Tests

```sh
cd hub && go test ./...      # unit, API contract and IMAP tests against an in-process IMAP server
cd apps && ./test.sh         # Swift tests, including the Mac journey against a real disposable hub (needs Go)
deploy/compare.sh /tmp/out   # Docker and native hubs compared (needs Docker)
cd hub && go run ./cmd/genclient   # regenerate the Swift and Kotlin clients from api/openapi.yaml
```

Automated tests never touch a real mail account or the real Keychain.

## Status

Piece 1 of the plan. Sending mail, other chat networks, notifications and the phone apps come in later pieces.
