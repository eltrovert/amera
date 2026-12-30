# Deploy

The server is one binary and one SQLite file. Run it where a machine that is usually on sits, or on a small VM. Every client talks to it over plain HTTP, so put it on a private network.

## Server with Docker

Copy [`compose.yml`](compose.yml) beside an `.env` holding `AMERA_LLM_KEY`, then:

```bash
docker compose up -d
docker compose exec amera amera token add laptop
```

The port binds to `127.0.0.1:8377` only. To reach it from other machines, publish it on a private network such as Tailscale, for example `tailscale serve --bg 8377`, or put a TLS-terminating reverse proxy in front of it. Do not expose it to the open internet: the only protection is a bearer token and the traffic is plain HTTP.

The database lives in the `amera-data` volume at `/data/amera.db`. Back it up with `docker run --rm -v <volume>:/data -v "$PWD":/backup alpine tar czf /backup/amera.tar.gz -C /data amera.db`, and restore by unpacking the same file while the container is stopped.

## Server without Docker

On a machine with Go:

```bash
go install github.com/eltrovert/amera/cmd/amera@latest
AMERA_DB=/var/lib/amera/amera.db AMERA_LISTEN=127.0.0.1:8377 AMERA_LLM_KEY_FILE=/etc/amera/llm-key $(go env GOPATH)/bin/amera serve
```

Write the settings in an environment file and run it under systemd with `restart=always`. The database file is opened by the server alone.

## Clients

Each machine needs the binary and its own token from `amera token add <machine>`. Put them in `~/.config/amera/env`:

```
AMERA_URL=http://<server>:8377
AMERA_TOKEN=<the token>
```

Hint from the CLI:

```bash
amera context --project demo
amera store --project demo "The build needs Go 1.27."
```

Then wire the hooks for [Claude Code, Codex, Amp and MCP clients](../README.md#connect-your-tools).

When the server cannot be reached, `store` and `hook` save the write under `~/.local/state/amera/queue` and exit 0. The queue keeps at most 1000 writes and drops the oldest first. To send the queue on a schedule rather than on the next successful command, install [`amera-client.service`](amera-client.service) and [`amera-client.timer`](amera-client.timer):

```bash
cp examples/amera-client.service examples/amera-client.timer ~/.config/systemd/user/
systemctl --user enable --now amera-client.timer
```

## Move the server

Stop the container, copy `/data/amera.db` (or restore a backup) to the new host, start it there, and point `AMERA_URL` at the new address. No memory is lost; each machine keeps its own token.
