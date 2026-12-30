# amera

Agentic Memory Engine & Retrieval Architecture: one memory shared by every machine and coding tool you use, over MCP or a CLI.

One Go binary is both server and client. The server keeps everything in one SQLite file that only it opens. Every machine sees every memory, work and personal. `area` is a label to filter by and never a permission.

amera is for one person with several machines. Each tool on each machine reads and writes the same server, so a memory saved on one is found on the others, and the server keeps working when a machine is off.

**The server has no transport security of its own.** Tokens authenticate each machine, but the traffic between a machine and the server is plain HTTP. Run it on a network only your own devices can reach, such as a [Tailscale](https://tailscale.com) network, or put another layer that encrypts in front of it. The memory holds text from your sessions, including what tools read and wrote, so treat the database file as private.

## Install

With Go 1.27 or newer, install the client and the server as one binary:

```bash
go install github.com/eltrovert/amera/cmd/amera@latest
```

That puts `amera` in `$(go env GOPATH)/bin`. On a machine that has no Go, take a built program from the [releases page](https://github.com/eltrovert/amera/releases) instead: `amera-linux-amd64`, `amera-linux-arm64`, `amera-darwin-arm64` or `amera-windows-amd64.exe`. Put it on your `PATH` and make it executable.

`amera version` prints the release the binary was built from.

## Quick start

You need Go 1.27 or newer, or Docker.

```bash
# Build one binary; it is both the server and the client.
go build -o amera ./cmd/amera

# Start the server. Give it a model key, or finished sessions wait in the queue.
export AMERA_LLM_KEY=<a key for the model>
./amera serve &

# Give each machine its own token. The token is printed once.
./amera token add laptop

# On that machine, the same binary is the client.
AMERA_URL=http://127.0.0.1:8377 AMERA_TOKEN=<the token> ./amera store --project demo "The build needs Go 1.27."
AMERA_URL=http://127.0.0.1:8377 AMERA_TOKEN=<the token> ./amera search "build needs"
```

Every setting of the server, with made-up values to copy from, is in [`examples/env.example`](examples/env.example).

To run the server in Docker instead, which keeps its database in a volume:

```bash
docker build -t amera .
docker run -d --name amera -p 127.0.0.1:8377:8377 -v amera-data:/data -e AMERA_LLM_KEY amera
```

`AMERA_LLM_KEY` is read from the environment of the command that starts the server. With Docker, `docker run -e AMERA_LLM_KEY` takes it from your shell and does not store it in the image.

## Server

`amera serve` reads its settings from the environment.

| Variable | Default | Meaning |
| --- | --- | --- |
| `AMERA_DB` | `amera.db` | SQLite file |
| `AMERA_LISTEN` | `127.0.0.1:8377` | address to listen on |
| `AMERA_LLM_URL` | `https://generativelanguage.googleapis.com/v1beta/openai` | any OpenAI-compatible API |
| `AMERA_LLM_MODEL` | `gemini-4-hydrogen` | model that turns a session turn into memories |
| `AMERA_LLM_KEY` or `AMERA_LLM_KEY_FILE` | | API key; without one, turns wait in the queue |
| `AMERA_WORK` | | comma-separated git owners or project globs labelled `work`, such as `acme,shop-api*` |
| `AMERA_NOTE_PLACEMENT` | | a file that says which project the notes of a folder go to; see [Import](#import) |

Every route except `/healthz` needs `Authorization: Bearer <token>`. `amera token add <machine>` on the server prints a new token once and stores only its SHA-256. `amera token revoke <machine>` and `amera token list` manage them. The token names the machine, so a client cannot write as another one.

| Route | Purpose |
| --- | --- |
| `POST /v1/turns` | queue one finished agent turn; answers `202 {"queued":true}`, also for a `uid` already seen |
| `GET /v1/context?project=&q=&limit=` | plain text to inject at the start of a turn; empty when nothing fits |
| `POST /v1/memories` | store one memory; answers `{"id":1,"created":true}` |
| `GET /v1/memories?q=&project=&area=&type=&limit=` | search |
| `GET /v1/memories/{id}` | one memory in full |
| `/mcp` | streamable HTTP MCP, stateless: `memory_search`, `memory_get`, `memory_timeline`, `memory_store` |
| `GET /healthz` | `{"ok":true,"memories":0,"queued":0,"dead":0}`; no auth |

No route deletes. `amera hide <id>` on the server hides a memory from search and context, and `amera hide --undo <id>` brings it back.

`amera oneoff <text>` on the server flags the stored sessions whose request contains the text as one-off runs, so what a new session is shown no longer starts with them. It never removes the flag.

A turn is JSON. `oneoff` is true for a run that no person asked for, a test or a scheduled job. It is kept and searched like any other, but its session summary is left out of what a new session is shown:

```json
{
  "uid": "random, chosen by the client",
  "harness": "amp",
  "session_id": "T-...",
  "project": "shop-api",
  "owner": "acme",
  "prompt": "...",
  "tool_calls": [{ "tool": "Bash", "input": "...", "status": "done", "output": "..." }],
  "files_read": ["a.go"],
  "files_modified": ["b.go"],
  "reply": "...",
  "at": "2026-12-30T08:00:00Z"
}
```

Secrets are scrubbed before anything touches the disk. Raw prompts never become memories: a turn is deleted once the model has turned it into zero to five memories and an updated session summary. After 5 failed attempts it is kept for 14 days and counted as `dead`. `amera retry-dead` queues dead turns again.

## Client

The client reads `AMERA_URL` and `AMERA_TOKEN` (or `AMERA_TOKEN_FILE`), and falls back to `~/.config/amera/env`, which holds the same `KEY=value` lines.

| Command | Purpose |
| --- | --- |
| `amera search [--project P] [--area A] [--limit N] [--json] <words>` | search all memories |
| `amera get <id>` | one memory in full |
| `amera store [--project P] [--type T] [--title T] <text>` | save a memory; reads stdin when the text is `-` |
| `amera context [--project P] [query]` | text to inject at session start |
| `amera hook claude-code`, `codex`, `json` | end-of-turn hooks; read what the tool passes them |
| `amera mcp` | stdio MCP bridge, for tools that cannot reach a remote server |
| `amera flush` | send what the offline queue holds |

`project` is the name of the git origin's repository, else the folder name. `owner` is the git origin's owner.

When the server cannot be reached, `store` and `hook` save the request under `~/.local/state/amera/queue`, one file each, and exit 0. The next successful command sends them. `search` and `context` give up after 3 seconds. Hooks never fail the tool that called them.

## Import

`amera import --db amera.db [--dry-run] [--report report.json] [--home dir]... <name>=<claude-mem.db>...` merges claude-mem databases into amera's. It opens its sources read-only, drops duplicates, scrubs secrets, leaves raw prompts out and can run again safely. Each `--home` is stored as `~`, so the same memory copied between machines counts once. A source can also be a folder of notes written by Claude Code's own folder memory: `<machine>=notes:<its projects folder>`, as in `laptop=notes:~/.claude/projects`. Each note becomes one memory of the project its folder stands for, kept whole and with its own date. Claude Code's name for a folder is its path with every separator turned into a dash, so a note goes to the longest known project whose name the folder's name ends with. A folder that fits no project, or whose own name has a dash in it while only a shorter project is known, is left out and counted. The same note on two machines is stored once.

A hidden folder, or one whose project cannot be read from its name, goes where `AMERA_NOTE_PLACEMENT` says. The file holds one folder and one project per line, and `examples/note-placement.txt` shows the form.

Import every source in one command, with `AMERA_WORK` set and the server stopped.

## Connect your tools

Each machine needs the address and its own token, in `~/.config/amera/env`:

```
AMERA_URL=http://media-server:8377
AMERA_TOKEN=<the token from `amera token add`>
```

### Claude Code

Put the token file in place, then wire two hooks into `~/.claude/settings.json`. `SessionStart` adds matching memories, `Stop` sends the finished turn. Use the full path to the binary, since hooks run without your shell's `PATH`.

```json
{
  "hooks": {
    "SessionStart": [
      { "matcher": "startup|clear|compact",
        "hooks": [{ "type": "command", "command": "/home/you/.local/bin/amera context", "timeout": 5 }] }
    ],
    "Stop": [
      { "hooks": [{ "type": "command", "command": "/home/you/.local/bin/amera hook claude-code", "timeout": 15 }] }
    ]
  }
}
```

`amera hook claude-code` reads the hook's JSON on stdin, including the transcript path, and never fails the session.

### Codex

Codex passes its notification as an argument, so point its `agent-turn-complete` notify hook at `amera hook codex`. That is Codex's `notify` setting, one line in `~/.codex/config.toml`:

```toml
notify = ["/home/you/.local/bin/amera", "hook", "codex"]
```

### Amp

Copy the plugin where Amp looks for it, then restart Amp:

```bash
mkdir -p ~/.config/amp/plugins
cp plugins/amp/amera.ts ~/.config/amp/plugins/
```

The plugin finds the `amera` binary on `PATH` or at `~/.local/bin/amera`, or wherever `AMERA_BIN` points. It adds matching memories at the start of a turn, sends the finished turn, and offers `amera_search`, `amera_get` and `amera_store`.

### Any MCP client

`amera mcp` is a stdio MCP server. Point the client at the binary:

```json
{
  "mcpServers": {
    "amera": { "command": "/home/you/.local/bin/amera", "args": ["mcp"] }
  }
}
```

The server itself also speaks MCP over HTTP at `/mcp`, for a client that can send an `Authorization` header. It is stateless and offers `memory_search`, `memory_get`, `memory_timeline` and `memory_store`.

## Deploy

A `docker compose` file for the server, and systemd units for the client on a machine that has no Docker, are in [`examples/`](examples/). See [`examples/deploy.md`](examples/deploy.md).

## Development

`go test ./...` needs no network. `docker build .` makes the server image, which keeps its database in `/data`; `docker build --build-arg VERSION=v1.2.3 .` stamps the version into the binary. CI runs `go vet` and `go test` on every push, and a `v*` tag builds and attaches programs for Linux amd64/arm64, macOS arm64 and Windows amd64 to a GitHub release.

## Reporting a problem

Open an issue with the version, the command and what you expected. If you found a way to read a memory without a token, or to reach the server from a network it should not be on, say so in the issue title and leave out the details until it is confirmed.

## Licence

MIT. See [LICENSE](LICENSE).
