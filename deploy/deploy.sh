#!/bin/sh
# Deploys a Signal image tag on this host and rolls back to the previous
# tag if the new version does not come up healthy.
#
# Installed as the forced command of a deploy-only SSH key, so the key can
# run nothing else (see deploy/README.md):
#   restrict,command="/opt/signal/deploy.sh" ssh-ed25519 AAAA… signal-deploy
# The client's command line is the tag:   ssh deploy@host sha-abc1234
# By hand on the host:                   /opt/signal/deploy.sh sha-abc1234
#
# The output ends up in public GitHub Actions logs, so this script never
# prints container logs or anything read from .env except the tag.
#
# Settings (environment):
#   SIGNAL_DIR         compose directory (default /opt/signal)
#   SIGNAL_SERVICES    services that run Signal images (default "server agent";
#                      ones missing from the compose file are skipped)
#   SIGNAL_HEALTH_URL  default https://$SIGNAL_DOMAIN/healthz (from .env)
#   SIGNAL_DOCKER_CONFIG  Docker config dir for pulls (default $SIGNAL_DIR/.docker)
#
# Rollback restores the previous image only. Migrations are not reverted, so
# migrations must stay compatible with the previous release.
set -eu

die() {
	echo "deploy: $*" >&2
	exit 1
}

dir=${SIGNAL_DIR:-/opt/signal}
cd "$dir" || die "cannot enter $dir"
[ -f .env ] || die "$dir/.env is missing"

# A Docker config of our own: the deploy user may be logged in to ghcr.io
# for other projects, and GHCR denies public images to credentials without
# access instead of falling back to anonymous pulls. For private images:
#   docker --config /opt/signal/.docker login ghcr.io
export DOCKER_CONFIG="${SIGNAL_DOCKER_CONFIG:-$dir/.docker}"
mkdir -p "$DOCKER_CONFIG"

tag=${1:-${SSH_ORIGINAL_COMMAND:-}}
printf '%s' "$tag" | grep -Eq '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$' || die "invalid image tag"

# One deploy at a time.
exec 9>"$dir/.deploy.lock"
flock -w 600 9 || die "another deploy is still running"

env_value() {
	sed -n "s/^$1=//p" .env | tail -n 1
}

set_tag() {
	if grep -q '^SIGNAL_TAG=' .env; then
		sed -i "s/^SIGNAL_TAG=.*/SIGNAL_TAG=$1/" .env
	else
		printf 'SIGNAL_TAG=%s\n' "$1" >>.env
	fi
}

services=
for s in $(docker compose config --services); do
	for want in ${SIGNAL_SERVICES:-server agent}; do
		[ "$s" = "$want" ] && services="$services $s"
	done
done
[ -n "$services" ] || die "no Signal services in the compose file"

health_url=${SIGNAL_HEALTH_URL:-}
if [ -z "$health_url" ]; then
	domain=$(env_value SIGNAL_DOMAIN)
	[ -n "$domain" ] || die "set SIGNAL_DOMAIN in .env or SIGNAL_HEALTH_URL"
	health_url="https://$domain/healthz"
fi

container_field() {
	id=$(docker compose ps -q "$1")
	[ -n "$id" ] || return 0
	docker inspect -f "$2" "$id"
}

# healthy waits for three health checks in a row to pass, then makes sure
# no Signal container is restarting (agents fail by crash-looping).
healthy() {
	passes=0
	tries=0
	while [ "$passes" -lt 3 ] && [ "$tries" -lt 45 ]; do
		tries=$((tries + 1))
		if [ "$(container_field server '{{.State.Status}}')" = running ] &&
			curl -fsS --max-time 5 -o /dev/null "$health_url" 2>/dev/null; then
			passes=$((passes + 1))
		else
			passes=0
		fi
		sleep 2
	done
	[ "$passes" -ge 3 ] || {
		echo "deploy: $health_url did not pass"
		return 1
	}
	sleep 10
	for s in $services; do
		state=$(container_field "$s" '{{.State.Status}} {{.RestartCount}}')
		[ "$state" = "running 0" ] || {
			echo "deploy: $s is not running cleanly ($state)"
			return 1
		}
	done
}

prev=$(env_value SIGNAL_TAG)
prev=${prev:-edge}
echo "deploy: $prev -> $tag ($services )"

# Pull first: a missing image changes nothing.
# shellcheck disable=SC2086 # word splitting of the service list is intended
SIGNAL_TAG=$tag docker compose pull --quiet $services || die "pulling $tag failed; nothing changed"

set_tag "$tag"
if docker compose up -d --remove-orphans && healthy; then
	# Unused Signal images older than a week; other projects' images are kept.
	docker image prune -af --filter "label=org.opencontainers.image.source=https://github.com/niklucky/signal" --filter "until=168h" >/dev/null || true
	echo "deploy: $tag is live"
	exit 0
fi

echo "deploy: rolling back to $prev"
set_tag "$prev"
if docker compose up -d --remove-orphans && healthy; then
	die "$tag was unhealthy; rolled back to $prev"
fi
die "$tag was unhealthy and $prev is unhealthy too; check the host"
