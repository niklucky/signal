# Signal

Go monitoring service: `cmd/server` (UI + agent API), `cmd/agent` (runs checks). See README.md.

## Commands
- `make dev-db`: local Postgres on 127.0.0.1:5544 (creates `signal_test` DB too)
- `make test-db`: full tests including Postgres integration tests (`SIGNAL_TEST_DATABASE_URL`; wipes that DB's schema)
- `make lint`: vet + gofmt

## Rules
- Public repo: never commit secrets. `.env` is gitignored; CI runs gitleaks.
- Every org-owned query takes `orgID` and filters by it. Return `store.ErrNotFound` for rows of other orgs (render 404, not 403).
- Templates/JS: the CSP is `script-src 'self'`, so no inline scripts or `hx-on`/inline handlers. Behaviour goes in `internal/web/static/app.js`.
- Secret header values are stored encrypted (`enc:v1:`), never rendered back, and decrypted only when building agent specs.
- `internal/check` is the agent wire protocol; keep JSON field names backward compatible.
- Agents must keep the private-address dial guard on by default (SSRF protection for shared agents).
- New migrations: add `internal/store/migrations/NNNN_name.sql`; never edit applied ones.
- The agent installer lives at `internal/web/install-agent.sh` (embedded, served at `/install-agent.sh`). Keep it POSIX `sh` and shellcheck-clean (`docker run --rm -v "$PWD/internal/web:/mnt" koalaman/shellcheck:v0.10.0 -s sh /mnt/install-agent.sh`).
- Agent assignment is paged and snapshot-consistent. A database trigger bumps `checks.revision` on every update; snapshots hash `id:revision` plus the encryption key fingerprint.
- Browser checks (`internal/browser`, agent only): every Chromium request must go through the per-run guarded proxy (`proxy.go`). Never add Chromium flags or CDP calls that bypass it (direct DNS, proxy bypass lists, QUIC/WebRTC UDP). Keep Chromium's site isolation on; cross-site iframes are followed over their own (non-flat) sessions in `frames.go`. Keep `chromedp` pinned to v0.14.x unless deliberately migrating its API.
- Alerting (`internal/alert`, server side): webhooks go through the private-address guard unless `SIGNAL_ALLOW_PRIVATE_WEBHOOKS`; Telegram bot tokens and webhook secrets are stored encrypted and never rendered back; errors must not echo bot tokens (they are in Bot API URLs). Incident open/resolve must stay idempotent (unique open incident per check), and notifications go through the `notifications` outbox.
- Deploys: every merge to main deploys `sha-<commit>` via `.github/workflows/deploy.yml` once both CI and Images passed for it. The deploy key's forced command is `/opt/signal/deploy.sh` (copy of `deploy/deploy.sh`, root-owned; workflows never update it, so reinstall it by hand after changing it). Keep it POSIX `sh`, shellcheck-clean, and silent about container logs and `.env` (Actions logs are public). Migrations must stay compatible with the previous release, since rollback restores images only.
