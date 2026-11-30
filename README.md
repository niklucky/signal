# Signal

Small, self-hostable uptime and API monitoring with distributed agents.

- **API checks**: custom method, headers (secret ones encrypted at rest), body, timeouts and assertions on status code, response time, headers, body, [gjson](https://github.com/tidwall/gjson/blob/master/SYNTAX.md) JSON paths and JSON Schema.
- **Browser checks**: load a page in headless Chromium and catch pages that respond but are broken: JS errors, console errors, failed XHR/fetch and subresources, blank pages, missing elements (CSS selectors), and slow Web Vitals (LCP, FCP, CLS).
- **Alerts**: Telegram (your own bot) and signed webhooks. A check is down only when it fails several runs in a row in enough locations, so one flaky agent does not page you; you get one message when it goes down and one when it recovers.
- **Agents in any region**: a single static binary that only makes outbound HTTPS requests. Each run records DNS, connect, TLS, TTFB and total time.
- **Multi-account**: every check belongs to an org. Shared agents run checks for everyone. Private agents run only their owner's checks.
- **Small footprint**: Go and Postgres. A server-rendered UI with htmx and uPlot, embedded in the binary.

> Status: early (milestone 4). See [Roadmap](#roadmap).

## Architecture

```
 signal-agent (eu) ─┐  outbound only: poll checks, post results
 signal-agent (us) ─┼────────────►  signal-server  ──►  Postgres
 signal-agent (sa) ─┘               (UI + agent API)
```

- `cmd/server`: control plane (web UI, agent API, retention jobs, admin CLI).
- `cmd/agent`: polls `GET /api/agent/v1/checks` every 30s, runs checks on their own schedule with jitter, and posts results in batches to `POST /api/agent/v1/results`. Results are buffered in memory (bounded) while the server is unreachable.
  - The check list is paged and tied to a snapshot of the agent's whole assignment. If the assignment changes mid-fetch the server answers `409` and the agent starts over. The agent only switches to a new set of checks once it has every page, and an unchanged assignment costs a single `304`.
- **Rollups**: results are rolled up hourly per check and agent (kept 400 days by default). Charts up to 24h use raw results; 7d/30d/90d use rollups. The check page compares regions, breaking mean latency into DNS, connect, TLS, server time and transfer.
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

## Installing agents

On any Linux server with systemd (Debian/Ubuntu and similar), open **Agents → Install a private agent** in the UI. It creates an enrollment token and shows a one-line command:

```sh
curl -fsSL --proto '=https' --tlsv1.2 https://signal.example.com/install-agent.sh \
  | sudo sh -s -- --server https://signal.example.com
```

It prompts for the enrollment token, which never appears in the command line or shell history. For automation, use `--token-file`. The installer requires an `https://` server.

The installer:
- downloads the release binary and verifies its SHA-256 checksum, and its build attestation when `gh` is available;
- creates a `signal-agent` system user;
- enrolls with the server, keeping the credentials in `/etc/signal-agent/agent.env` (readable only by root and the agent);
- installs a hardened systemd unit.

Re-run it with `--upgrade` to update the binary, or with `--uninstall` to remove everything. For the shared pool, the operator creates tokens on the server with `signal-server agent enroll-token -region eu-central`.

Enrollment tokens can be single-use or multi-use, they expire after 1 hour to 7 days, and they can be revoked. An agent exchanges one for its own permanent token at `POST /api/agent/v1/enroll`. Docker users can instead create a manual agent token (Agents page) and pass it as `SIGNAL_AGENT_TOKEN`.

Releases (`v*` tags) publish `signal-agent-linux-{amd64,arm64}` and `signal-server-linux-{amd64,arm64}` with `checksums.txt` and build-provenance attestations. Verify a binary with `gh attestation verify signal-agent-linux-amd64 --repo niklucky/signal`.

### Browser checks

Agents run browser checks only when started with `SIGNAL_BROWSER=auto` (or the path to a Chromium/Chrome binary) and the browser passes a self-test at startup. Only those agents get browser checks; the agents page shows which can.

- **Installer:** add `--browser`. On Debian it installs Chromium; elsewhere it uses an existing Chromium or Google Chrome (not the Ubuntu snap). The systemd unit stays hardened except for what Chromium needs: JIT (`MemoryDenyWriteExecute=no`), the user/PID/network namespaces of its sandbox, and a syscall deny-list instead of an allow-list. `--upgrade --no-browser` turns it off again.
- **Docker:** `ghcr.io/niklucky/signal-agent-browser` bundles Chromium; see [deploy/README.md](deploy/README.md#browser-agents-in-docker) for the seccomp profile it needs.

Custom headers of a browser check (secret ones encrypted, as for API checks) are sent only to the page's own origin, never to third-party resources or redirects to other origins. When a browser check fails, the agent keeps a screenshot and the list of requests the page made; the check page links to them for the newest 20 failures.

Each run starts a fresh browser with a throwaway profile (no shared cookies or cache between runs) and runs at most `SIGNAL_BROWSER_CONCURRENCY` pages at once. Chromium sends all traffic through a proxy inside the agent that applies the same private-address guard as HTTP checks, so pages cannot reach the agent's network through subresources, redirects, XHR, WebSockets or WebRTC. The guard also refuses the agent host's own addresses. On shared agents, add host-level egress filtering as a second layer. Keep Chromium's sandbox on: run the agent as a regular user. `SIGNAL_BROWSER_NO_SANDBOX=true` is for containers that cannot provide it, and is risky on shared agents.

By default agents **refuse to connect to private, loopback and link-local addresses** (including cloud metadata at 169.254.169.254). That protects hosts running shared agents from SSRF. To monitor internal services, start a *private* agent with `SIGNAL_ALLOW_PRIVATE_TARGETS=true`.

## Team

Accounts are created by invitation (or with `signal-server useradd` on the server). Under **Team**, an owner creates an invite link: it is shown once, works for 7 days and for one person, who creates an account (or signs in) and joins the org. The operator can do the same with `signal-server invite -org ID`. Owners manage members, roles and invites; members manage checks, agents and alerts. An org always keeps at least one owner. A user can belong to several orgs and switch between them under **Settings**, where they can also change their password (which signs out their other sessions).

## Alerts

Add channels under **Alerts**, then choose them per check (new checks use all of the org's channels).

- **Telegram:** create a bot with [@BotFather](https://t.me/BotFather), paste its token (verified, then stored encrypted), send the bot a message or add it to a group, and pick the chat with **Find chats**.
- **Webhook:** Signal POSTs JSON (`event` is `opened`, `resolved` or `test`, plus the check, incident, failing locations and cause). With a signing secret, verify `X-Signal-Signature: sha256=<hex HMAC-SHA256(secret, X-Signal-Timestamp + "." + body)>` and reject old timestamps. Webhooks are sent from the server, so private and loopback addresses are refused unless `SIGNAL_ALLOW_PRIVATE_WEBHOOKS=true`.

Each check's rule says how many runs in a row decide a location's state (default 2: two failures make it failing, two passes make it recovered) and how many failing locations open an incident (default 2, or all locations expected to run the check if fewer). A location is a region, or an agent without one; online agents that should run a check count as expected even when they are late, so one location cannot page you alone. An incident closes when every location that failed has recovered. A location that stopped reporting cannot show that, so you can also close an incident by hand. Pausing or deleting a check closes its incident with a CLOSED message, not RECOVERED. Only runs after the check or its rule last changed count. Failed deliveries are retried with backoff for about four hours, in order: a channel never hears RECOVERED before DOWN.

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
| `SIGNAL_RETENTION_DAYS` | `30` | raw results |
| `SIGNAL_ROLLUP_RETENTION_DAYS` | `400` | hourly rollups (charts beyond 24h) |
| `SIGNAL_ALLOW_PRIVATE_WEBHOOKS` | `false` | let webhooks reach private/loopback addresses |
| `SIGNAL_LOG_LEVEL` | `info` | |

Agent:

| Variable | Default | |
|---|---|---|
| `SIGNAL_SERVER_URL` | – | required |
| `SIGNAL_AGENT_TOKEN` | – | required |
| `SIGNAL_ALLOW_PRIVATE_TARGETS` | `false` | keep `false` on shared agents |
| `SIGNAL_CONCURRENCY` | `32` | max concurrent checks |
| `SIGNAL_BROWSER` | off | `auto` or a Chromium/Chrome path enables browser checks |
| `SIGNAL_BROWSER_CONCURRENCY` | `2` | max concurrent browser checks |
| `SIGNAL_BROWSER_NO_SANDBOX` | `false` | disable Chromium's sandbox (containers only) |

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
2. ~~**M2**: region selection per check, paginated check assignment, agent enrollment and install script (systemd), releases with provenance, hourly rollups and latency-by-region charts.~~
3. ~~**M3**: browser checks with headless Chromium: JS errors, failed XHR/fetch, broken resources, DOM assertions, blank-page detection, Web Vitals, screenshot and request log on failure.~~
4. ~~**M4**: alerting (Telegram, webhooks) with multi-region failure confirmation; invites and account management.~~

## License

MIT
