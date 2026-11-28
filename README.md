# Signal

Small, self-hostable uptime and API monitoring with distributed agents.

- **API checks**: custom method, headers (secret ones encrypted at rest), body, timeouts and assertions on status code, response time, headers, body, [gjson](https://github.com/tidwall/gjson/blob/master/SYNTAX.md) JSON paths and JSON Schema.
- **Agents in any region**: a single static binary that only makes outbound HTTPS requests. Each run records DNS, connect, TLS, TTFB and total time.
- **Multi-account**: every check belongs to an org. Shared agents run checks for everyone. Private agents run only their owner's checks.
- **Small footprint**: Go and Postgres. A server-rendered UI with htmx and uPlot, embedded in the binary.

> Status: early (milestone 1). Browser checks, alerting and agent enrollment are next. See [Roadmap](#roadmap).

## Architecture

```
 signal-agent (eu) ─┐  outbound only: poll checks, post results
 signal-agent (us) ─┼────────────►  signal-server  ──►  Postgres
 signal-agent (sa) ─┘               (UI + agent API)
```

- `cmd/server`: control plane (web UI, agent API, retention jobs, admin CLI).
- `cmd/agent`: polls `GET /api/agent/v1/checks` every 30s, runs checks on their own schedule with jitter, and posts results in batches to `POST /api/agent/v1/results`. Results are buffered in memory (bounded) while the server is unreachable.
  - The check list is paged and tied to a snapshot of the agent's whole assignment. If the assignment changes mid-fetch the server answers `409` and the agent starts over. The agent only switches to a new set of checks once it has every page, and an unchanged assignment costs a single `304`.
- **Regions**: every agent has a region label (e.g. `eu-central`). A check runs from all available agents by default, or only from the regions selected on the check form.
- `internal/check`: check spec, runner and assertions. The agent runs checks with this package and the server validates them with it.

## Quick start (local)

Requires Go 1.26+ and Docker.

```sh
make dev-db                      # Postgres on 127.0.0.1:5544
cp .env.example .env
# set SIGNAL_SECRET_KEY=$(openssl rand -base64 32), SIGNAL_LISTEN=127.0.0.1:8080
make build

./bin/signal-server useradd -email you@example.com -org "My org"   # prompts for password
./bin/signal-server agent add -name local -region local             # prints a token (shared agent)
make run-server

# in another terminal
SIGNAL_AGENT_TOKEN=sig_agent_... make run-agent
```

Open http://127.0.0.1:8080, sign in and create a check. Agents pick up changes within 30 seconds.

By default agents **refuse to connect to private, loopback and link-local addresses** (including cloud metadata at 169.254.169.254). That protects hosts running shared agents from SSRF. To monitor internal services, start a *private* agent with `SIGNAL_ALLOW_PRIVATE_TARGETS=true`.

## Configuration

Server:

| Variable | Default | |
|---|---|---|
| `SIGNAL_DATABASE_URL` | – | Postgres URL (required) |
| `SIGNAL_SECRET_KEY` | – | base64 32-byte key encrypting secret headers (required). Back it up. |
| `SIGNAL_LISTEN` | `:8080` | |
| `SIGNAL_BASE_URL` | `http://localhost:8080` | public URL |
| `SIGNAL_COOKIE_SECURE` | `true` | set `false` only for plain-HTTP local dev |
| `SIGNAL_TRUST_PROXY` | `false` | use `X-Forwarded-For` (behind a reverse proxy) |
| `SIGNAL_RETENTION_DAYS` | `30` | |
| `SIGNAL_LOG_LEVEL` | `info` | |

Agent:

| Variable | Default | |
|---|---|---|
| `SIGNAL_SERVER_URL` | – | required |
| `SIGNAL_AGENT_TOKEN` | – | required |
| `SIGNAL_ALLOW_PRIVATE_TARGETS` | `false` | keep `false` on shared agents |
| `SIGNAL_CONCURRENCY` | `32` | max concurrent checks |

## Development

```sh
make test      # unit tests
make test-db   # unit + Postgres integration tests (uses the dev database's signal_test DB)
make lint
```

## Deployment

See [deploy/README.md](deploy/README.md). CI builds multi-arch images to `ghcr.io/niklucky/signal-server` and `ghcr.io/niklucky/signal-agent`. Deploys are a manual, environment-protected workflow.

## Roadmap

1. ~~**M1**: HTTP/API checks, assertions, single/multi agent, UI, auth.~~
2. **M2**: ~~region selection per check, paginated check assignment~~; agent enrollment and install script (systemd), signed releases; rollups and latency-by-region charts.
3. **M3**: browser checks with headless Chromium: JS errors, failed XHR/fetch, broken resources, DOM assertions, blank-page detection, Web Vitals, screenshot/HAR on failure.
4. **M4**: invites and account management, alerting (Telegram, webhooks) with multi-region failure confirmation.

## License

MIT
