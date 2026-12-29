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
./switchboard-hub serve -config hub.json     # see deploy/hub.example.json
./switchboard-hub pair  -config hub.json     # prints a one-time pairing code
```

Passwords are never in the config. `password_ref` names where they live: `env:NAME`, `file:/run/secrets/name`
or `keychain:SERVICE/ACCOUNT` (macOS Keychain). The IMAP connection is read-only: folders are opened with
EXAMINE and bodies fetched with BODY.PEEK, so Switchboard never changes your mailbox.

The hub speaks HTTPS when `tls_cert` and `tls_key` are set. Without them it serves plain HTTP; use that only on a
private network such as Tailscale or behind a TLS proxy.

## Docker

```sh
docker build -t switchboard-hub hub
docker run -v hub-data:/data -v ./hub.json:/etc/switchboard/hub.json:ro -p 8443:8443 switchboard-hub
docker exec <container> switchboard-hub pair -config /etc/switchboard/hub.json
```

`deploy/demo.sh` starts a GreenMail test mail server with sample mail beside the hub image and prints the inbox
and a search result. It uses no real account.

## Mac app

```sh
cd apps && swift run SwitchboardMac
```

Enter the hub address and pairing code. The device token is kept in the Keychain.

## Tests

```sh
cd hub && go test ./...      # unit, API contract and IMAP tests against an in-process IMAP server
cd apps && ./test.sh         # SwitchboardKit tests (Swift Testing)
```

Automated tests never touch a real mail account or the real Keychain.

## Status

Piece 1 of the plan. Sending mail, other chat networks, notifications and the phone apps come in later pieces.
