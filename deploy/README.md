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

`.github/workflows/deploy.yml` deploys every merge to `main`: once CI has passed and the Images workflow has published `sha-<commit>` images (whichever finishes last triggers it; re-running a failed CI run deploys once it passes), it SSHes into the host with a deploy-only key. The key's forced command is `deploy.sh`, so it can only deploy an image tag. The script:

- pulls the Signal images (`server`, `agent`) for the tag; a missing image changes nothing;
- records the tag as `SIGNAL_TAG` in `.env` and runs `docker compose up -d`;
- waits for `https://$SIGNAL_DOMAIN/healthz` to pass three times in a row and for no Signal container to restart;
- otherwise rolls back to the previous tag and fails the run.

Rollback restores images only, not the database, so migrations must stay compatible with the previous release. To roll back by hand, run the workflow (**Actions → Deploy → Run workflow**) with an older `sha-xxxxxxx` tag, or run `/opt/signal/deploy.sh sha-xxxxxxx` on the host.

Set it up once:

```sh
# On the host (as root): install the script outside the deploy user's reach.
install -o root -g root -m 755 deploy.sh /opt/signal/deploy.sh

# Locally: a key that may only run the script.
ssh-keygen -t ed25519 -N '' -C signal-deploy -f signal_deploy
# Append to ~deploy/.ssh/authorized_keys on the host:
#   restrict,command="/opt/signal/deploy.sh" <contents of signal_deploy.pub>
```

Under **Settings → Environments → production**:

- Deployment branches: **Selected branches → `main`** only. Otherwise a run of the workflow file from an unreviewed branch could get the SSH key. The workflow also refuses non-`main` refs.
- Secrets: `DEPLOY_SSH_KEY` (the private `signal_deploy` key; delete the local copy afterwards) and `DEPLOY_KNOWN_HOSTS` (`ssh-keyscan -t ed25519 your.host`).
- Variables: `DEPLOY_HOST`, `DEPLOY_USER`.
- Optionally required reviewers, so that every deploy waits for approval.

Application secrets stay in `/opt/signal/.env` on the host and never pass through GitHub. Workflows never run with secrets on pull requests from forks: CI uses `pull_request` (not `pull_request_target`), and deploys only run from the protected environment. Actions logs of a public repository are public, so `deploy.sh` prints no container logs.

## Releases

`.github/workflows/release.yml` publishes binaries for the agent installer when a `v*` tag is pushed. Configure once under **Settings**:

- **Rules → Rulesets → New tag ruleset**: target `v*`, restrict creation, update and deletion to maintainers. Without it, anyone with write access could tag unreviewed code.
- **Environments → `release`**: add yourself as a required reviewer. Publishing and signing then wait for your approval.
- **General → Releases → Enable immutable releases**: published assets can no longer be replaced, so the installer's checksum and attestation checks refer to fixed files.

The workflow also refuses tags whose commit is not on `main`. Its build job runs read-only; only the publish job, which runs no repository code, gets release and signing permissions.

## Running agents

Shared-pool agents on your own servers:

```sh
# on the Signal host: create a token (valid 24h, one agent)
docker compose exec server signal-server agent enroll-token -region eu-central
# on the agent server: run the printed command and paste the token when prompted
curl -fsSL --proto '=https' --tlsv1.2 https://signal.example.com/install-agent.sh | sudo sh -s -- --server https://signal.example.com
```

Shared agents run every tenant's checks. Keep `--allow-private` off on them, and consider host-level egress filtering as defense in depth. List or revoke tokens with `signal-server agent enroll-tokens` and `signal-server agent revoke-token -id N`. If the agent host has an authenticated `gh` CLI, the installer also verifies the binary's build attestation; `--require-provenance` makes that mandatory.

The installer downloads binaries from GitHub releases, so tag a release (`git tag v0.2.0 && git push --tags`) before the first install. Or with Docker and a manual token:

```sh
docker run -d --restart unless-stopped --name signal-agent \
  -e SIGNAL_SERVER_URL=https://signal.example.com \
  -e SIGNAL_AGENT_TOKEN=sig_agent_... \
  ghcr.io/niklucky/signal-agent:edge
```

### Browser agents in Docker

`ghcr.io/niklucky/signal-agent-browser` bundles Chromium and enables browser checks. Chromium's sandbox needs user namespaces, which Docker's default seccomp profile blocks, so run it with the profile in this directory:

```sh
curl -fsSLO https://raw.githubusercontent.com/niklucky/signal/main/deploy/chromium-seccomp.json
docker run -d --restart unless-stopped --name signal-agent-browser \
  --security-opt seccomp="$PWD/chromium-seccomp.json" --memory 2g \
  -e SIGNAL_SERVER_URL=https://signal.example.com \
  -e SIGNAL_AGENT_TOKEN=sig_agent_... \
  ghcr.io/niklucky/signal-agent-browser:edge
```

`chromium-seccomp.json` is Docker's default profile ([moby/profiles](https://github.com/moby/profiles/blob/9ee3204f0d0cfa19ca2c6a7b0fcf5a2b353954ae/seccomp/default.json), Apache-2.0) plus one rule: `clone` and `unshare` may create user, PID and network namespaces, the ones Chromium's sandbox uses. Mount, IPC, UTS and cgroup namespaces stay blocked. The image runs the agent under `tini`, which reaps Chromium's leftover processes. The agent logs `browser checks enabled` once the browser passes its self-test; otherwise it explains why and runs HTTP checks only. `SIGNAL_BROWSER_NO_SANDBOX=true` also works without the profile, but only use it on private agents: with the sandbox off, a compromised renderer runs with the agent's privileges.
