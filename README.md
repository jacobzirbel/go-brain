# go-brain

A self-hosted memory server for Claude and other [MCP](https://modelcontextprotocol.io) clients.

Your AI sessions read and write markdown files organized into **namespaces** (one per project or area of life). Every change an agent makes is live immediately, and is also queued for you to **approve or reject** in a small web UI, so memory doesn't drift without you noticing.

- **One binary, one SQLite file.** No external database or vector store.
- **Full-text search** over everything, via SQLite FTS5.
- **Review queue:** see a diff of each agent edit and approve it or roll it back.
- **Works with Claude.ai, Claude Desktop and Claude Code** through the built-in OAuth flow, or with any client that sends a bearer token.
- **Section-level editing**, so agents can update one heading of a file without rewriting all of it.

## Quick start: a fresh VM

You need a Linux VM with ports 80 and 443 open and a domain whose DNS points at the VM.

```sh
git clone https://github.com/jacobzirbel/go-brain && cd go-brain
sudo ./deploy/install.sh brain.example.com
```

The script installs Docker if it's missing, generates a secret key and UI password into `.env`, and starts go-brain behind [Caddy](https://caddyserver.com), which gets the HTTPS certificate. It prints the URLs and credentials when it finishes.

To update later, run `git pull`, then the same command again. Your `.env` and data are kept.

### Manual Docker Compose setup

```sh
cp .env.example .env   # set DOMAIN, SECRET_KEY, FRONTEND_PASSWORD
docker compose up -d
```

### Docker only, without HTTPS (local use)

```sh
docker run -d --name go-brain -p 3049:3049 \
  -e SECRET_KEY="$(openssl rand -hex 32)" -e FRONTEND_PASSWORD=change-me \
  -v go-brain-data:/data ghcr.io/jacobzirbel/go-brain:latest
```

### From source

You need Go 1.22+ and a C compiler, because the SQLite driver uses cgo.

```sh
make build
SECRET_KEY=... FRONTEND_PASSWORD=... ./go-brain
```

[`deploy/systemd/go-brain.service`](deploy/systemd/go-brain.service) runs the binary as a hardened systemd service.

## Connect a client

The MCP endpoint is `https://<your-domain>/mcp`.

**Claude.ai / Claude Desktop:** go to Settings → Connectors → Add custom connector and enter the endpoint URL. An authorize page opens; enter your `SECRET_KEY` there.

**Claude Code:**

```sh
claude mcp add --transport http gobrain https://<your-domain>/mcp
```

Then run `/mcp` inside Claude Code to authenticate. Clients that accept a static header can skip OAuth and send `Authorization: Bearer <SECRET_KEY>`.

**Review UI:** open `https://<your-domain>/ui/` and sign in with `FRONTEND_PASSWORD`.

## Configuration

All configuration is through environment variables.

| Variable | Default | |
|---|---|---|
| `SECRET_KEY` | required | Grants full access. Entered on the authorize page, or sent as a bearer token. Use 32+ random characters. |
| `FRONTEND_PASSWORD` | empty (UI login off) | Password for the review UI. |
| `BASE_URL` | derived from each request | Public origin, e.g. `https://brain.example.com`. Set it whenever the server sits behind a proxy. |
| `TRUST_PROXY` | `false` | Honour `X-Forwarded-*` headers. Enable it only when a proxy you control is the sole way in. |
| `PORT` | `3049` | Listen port. |
| `DB_PATH` | `brain.db` | SQLite file. In the container image it is `/data/brain.db`. |
| `DOMAIN` | | Read only by `compose.yaml`, which uses it for Caddy and `BASE_URL`. |

## Tools exposed over MCP

`boot`, `read`, `search`, `tree`, `namespaces`, `create`, `edit`, `append`, `append_to_section`, `upsert_section`, `force_write`, `move`, `move_many`, `archive`, `remove`, `wrap`, plus `lint` and `recent` for maintenance.

A typical session calls `boot(namespace)` to load that namespace's `index.md` (standing instructions) and `state.md` (where things stand), works, and ends with `wrap` to write a journal entry and update the state.

[`CONTEXT.md`](CONTEXT.md) defines the vocabulary, and [`docs/adr/`](docs/adr) records the design decisions.

## Backups

Everything lives in a single SQLite file. With Docker Compose:

```sh
docker compose stop go-brain
docker run --rm -v go-brain_brain-data:/data -v "$PWD":/backup alpine \
  cp /data/brain.db /backup/brain-$(date +%F).db
docker compose start go-brain
```

To export one namespace as a zip of markdown files, open `/ui/export/<namespace>.zip` in the UI.

## Security model

go-brain is **single-user**. Anyone who has `SECRET_KEY`, or a token issued through the OAuth flow, can read and write every namespace.

- Wrong secrets and passwords are rate-limited per IP address: 10 failures in 15 minutes.
- OAuth requires PKCE (S256). Authorization codes expire after 10 minutes and work only once.
- Issued access tokens do not expire. **Rotating `SECRET_KEY` does not revoke them.** To sign every client out, clear the `oauth_tokens` table.

## Development

```sh
make test   # needs the sqlite_fts5 build tag, which make sets
make vet
```

The code is one `main` package: `main.go` (wiring), `config.go`, `oauth.go`, `mcp.go`, `tools.go` (MCP tools), `store.go` (SQLite), `ui.go` (review UI). Templates live in `web/templates/` and are embedded in the binary.
