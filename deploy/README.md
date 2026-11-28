# Deploying Signal

The production stack is Caddy (automatic TLS) in front of `signal-server` and Postgres, run with Docker Compose on one host.

## One-time host setup

```sh
# As root on the host (Debian/Ubuntu with Docker installed):
adduser --disabled-password --gecos "" deploy
usermod -aG docker deploy
mkdir -p /opt/signal && chown deploy:deploy /opt/signal

# As deploy:
cd /opt/signal
# copy docker-compose.yml and Caddyfile from this directory
cp env.example .env && chmod 600 .env   # fill in values
docker compose up -d
docker compose exec server signal-server useradd -email you@example.com -org "Me"
docker compose exec server signal-server agent add -name fra-1 -region eu-central
```

Back up `SIGNAL_SECRET_KEY` somewhere safe. Without it, stored secret headers cannot be decrypted.

## GitHub Actions deploys

`.github/workflows/deploy.yml` SSHes into the host and runs `docker compose pull && up -d` with the chosen image tag. Configure it under **Settings → Environments → production**:

- Required reviewers (so a deploy needs approval).
- Deployment branches: **Selected branches → `main`** only. Otherwise a run of the workflow file from an unreviewed branch could get the SSH key once approved. The workflow also refuses non-`main` refs.
- Secrets: `DEPLOY_SSH_KEY` (a key that only the `deploy` user accepts) and `DEPLOY_KNOWN_HOSTS` (`ssh-keyscan -t ed25519 your.host`).
- Variables: `DEPLOY_HOST`, `DEPLOY_USER`.

Application secrets stay in `/opt/signal/.env` on the host and never pass through GitHub. Workflows never run with secrets on pull requests from forks: CI uses `pull_request` (not `pull_request_target`), and deploys only run from the protected environment.

## Running agents

Shared-pool agents on your own servers:

```sh
# on the Signal host: create a token (valid 24h, one agent)
docker compose exec server signal-server agent enroll-token -region eu-central
# on the agent server: run the printed command
curl -fsSL https://signal.example.com/install-agent.sh | sudo sh -s -- --server https://signal.example.com --token sig_enroll_...
```

Shared agents run every tenant's checks. Keep `--allow-private` off on them, and consider host-level egress filtering as defense in depth.

The installer downloads binaries from GitHub releases, so tag a release (`git tag v0.2.0 && git push --tags`) before the first install. Or with Docker and a manual token:

```sh
docker run -d --restart unless-stopped --name signal-agent \
  -e SIGNAL_SERVER_URL=https://signal.example.com \
  -e SIGNAL_AGENT_TOKEN=sig_agent_... \
  ghcr.io/niklucky/signal-agent:edge
```
