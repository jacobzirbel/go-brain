# go-brain

## Commands

**Test:** `make test` (runs `CGO_ENABLED=1 go test -tags sqlite_fts5 -count=1 ./...`)

The `sqlite_fts5` tag is required — `mattn/go-sqlite3` must be built with fts5 support or every test fails at store setup with "no such module: fts5".

**Layout:** one `main` package. `main.go` (wiring, lifecycle), `config.go` (env), `oauth.go`, `mcp.go`, `httputil.go`, `tools.go` (MCP tool surface), `store.go` (SQLite), `ui.go` (review UI handlers). UI HTML/CSS/JS live in `web/templates/` and are embedded at build time. Deployment files are in `deploy/`, `Dockerfile` and `compose.yaml`.

## Agent skills

### Issue tracker

Issues live as local markdown under `.scratch/<feature-slug>/`. See `docs/agents/issue-tracker.md`.

### Triage labels

Default vocabulary (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`), recorded as a `Status:` line in each issue file. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `CONTEXT.md` + `docs/adr/` at the repo root. See `docs/agents/domain.md`.
