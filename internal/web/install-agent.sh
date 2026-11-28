#!/bin/sh
# Signal agent installer for Linux with systemd (Debian/Ubuntu and similar).
#
# Install and enroll (prompts for the enrollment token, so it never appears
# in the process list or shell history):
#   curl -fsSL --proto '=https' --tlsv1.2 https://signal.example.com/install-agent.sh \
#     | sudo sh -s -- --server https://signal.example.com
#
# Automation: put the token in a root-only file and pass --token-file PATH.
#
# Upgrade, or finish an interrupted install (keeps the credentials):
#   ... | sudo sh -s -- --upgrade
#
# Uninstall:
#   ... | sudo sh -s -- --uninstall
#
# Options:
#   --server URL          Signal server URL (https://; required for a new install)
#   --token-file PATH     read the enrollment token from a file
#   --token TOKEN         enrollment token on the command line (visible to other
#                         local users and in shell history; prefer the prompt)
#   --name NAME           agent name (default: hostname)
#   --version TAG         release to install, e.g. v0.2.0 (default: latest)
#   --allow-private       allow checks against private networks (private agents only)
#   --require-provenance  refuse to install unless the GitHub build attestation
#                         verifies (needs an authenticated `gh` CLI)
#   --binary PATH         install this signal-agent binary instead of downloading
#                         (air-gapped hosts; you are responsible for verifying it)
#   --insecure-http       allow an http:// server URL (development only)
#   --upgrade             replace the binary, rewrite the unit and restart
#   --uninstall           stop and remove the agent and what the installer created
#
# What it does: downloads the signal-agent release binary from GitHub,
# verifies its SHA-256 checksum (and its build attestation when `gh` is
# available), creates a dedicated "signal-agent" system user, installs a
# hardened systemd unit, enrolls with the server (credentials in
# /etc/signal-agent/agent.env, readable only by root and the agent) and
# starts the service.

set -eu

REPO="niklucky/signal"
BIN="/usr/local/bin/signal-agent"
CONF_DIR="/etc/signal-agent"
CRED_FILE="$CONF_DIR/agent.env"
STATE_DIR="/var/lib/signal-agent-installer"
USER_MARKER="$STATE_DIR/created-user"
PRIVATE_SETTING="$STATE_DIR/allow-private"
UNIT="/etc/systemd/system/signal-agent.service"
USER_NAME="signal-agent"

SERVER=""
TOKEN=""
TOKEN_FILE=""
NAME=""
VERSION="latest"
ALLOW_PRIVATE=""
MODE="install"
LOCAL_BINARY=""
REQUIRE_PROVENANCE="false"
INSECURE_HTTP="false"

die() { echo "error: $*" >&2; exit 1; }
warn() { echo "warning: $*" >&2; }
info() { echo "==> $*"; }

while [ $# -gt 0 ]; do
	case "$1" in
	--server) SERVER="${2:-}"; shift 2 ;;
	--token) TOKEN="${2:-}"; shift 2; warn "--token exposes the token to other local users and shell history; prefer the prompt or --token-file" ;;
	--token-file) TOKEN_FILE="${2:-}"; shift 2 ;;
	--name) NAME="${2:-}"; shift 2 ;;
	--version) VERSION="${2:-}"; shift 2 ;;
	--allow-private) ALLOW_PRIVATE="true"; shift ;;
	--require-provenance) REQUIRE_PROVENANCE="true"; shift ;;
	--binary) LOCAL_BINARY="${2:-}"; shift 2 ;;
	--insecure-http) INSECURE_HTTP="true"; shift ;;
	--upgrade) MODE="upgrade"; shift ;;
	--uninstall) MODE="uninstall"; shift ;;
	-h | --help) sed -n '2,40p' "$0" 2>/dev/null || true; exit 0 ;;
	*) die "unknown option: $1" ;;
	esac
done

[ "$(id -u)" -eq 0 ] || die "run as root (sudo)"
[ "$(uname -s)" = "Linux" ] || die "only Linux is supported"
command -v systemctl >/dev/null 2>&1 || die "systemd is required"

uninstall() {
	info "Stopping and removing signal-agent"
	systemctl disable --now signal-agent.service 2>/dev/null || true
	rm -f "$UNIT" "$BIN"
	rm -rf "$CONF_DIR"
	systemctl daemon-reload
	# Only remove the account if this installer created it.
	if [ -f "$USER_MARKER" ] && id "$USER_NAME" >/dev/null 2>&1; then
		userdel "$USER_NAME" 2>/dev/null || true
	fi
	rm -rf "$STATE_DIR"
	info "Removed. Delete the agent on the server's Agents page as well."
}

if [ "$MODE" = "uninstall" ]; then
	uninstall
	exit 0
fi

case "$(uname -m)" in
x86_64 | amd64) ARCH="amd64" ;;
aarch64 | arm64) ARCH="arm64" ;;
*) die "unsupported architecture: $(uname -m)" ;;
esac

if [ "$VERSION" = "latest" ]; then
	BASE="https://github.com/$REPO/releases/latest/download"
elif printf '%s\n' "$VERSION" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$'; then
	# Strict semver: no '/' or '..', so the URL cannot leave this repository.
	BASE="https://github.com/$REPO/releases/download/$VERSION"
else
	die "invalid --version: $VERSION (expected latest or vX.Y.Z)"
fi

if [ "$MODE" = "install" ]; then
	[ -n "$SERVER" ] || die "--server is required"
	case "$SERVER" in
	https://*) ;;
	http://*) [ "$INSECURE_HTTP" = "true" ] || die "--server must use https:// (use --insecure-http for development only)" ;;
	*) die "--server must start with https://" ;;
	esac
	[ ! -f "$CRED_FILE" ] || die "$CRED_FILE exists: the agent is already enrolled. Run with --upgrade to finish or update the installation, or --uninstall first."
	if [ -n "$TOKEN_FILE" ]; then
		[ -f "$TOKEN_FILE" ] || die "--token-file: $TOKEN_FILE not found"
		TOKEN="$(tr -d ' \r\n' <"$TOKEN_FILE")"
	elif [ -z "$TOKEN" ]; then
		[ -r /dev/tty ] || die "no terminal to prompt for the token; use --token-file"
		printf "Enrollment token (from the Agents page): " >/dev/tty
		stty -echo </dev/tty 2>/dev/null || true
		read -r TOKEN </dev/tty || true
		stty echo </dev/tty 2>/dev/null || true
		printf "\n" >/dev/tty
	fi
	case "$TOKEN" in sig_enroll_*) ;; *) die "expected an enrollment token (sig_enroll_...)" ;; esac
	# Fail early if the account exists but is not ours, before spending the token.
	if id "$USER_NAME" >/dev/null 2>&1 && [ ! -f "$USER_MARKER" ]; then
		die "user $USER_NAME exists but was not created by this installer; refusing to give it the agent's credentials"
	fi
else
	[ -f "$CRED_FILE" ] || die "no enrolled agent found ($CRED_FILE missing); run a new install"
fi

fetch() { # url dest
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q --https-only -O "$2" "$1"
	else
		die "curl or wget is required"
	fi
}

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
trap 'exit 130' INT TERM # exit (running the EXIT trap) instead of continuing

ASSET="signal-agent-linux-$ARCH"
if [ -n "$LOCAL_BINARY" ]; then
	[ -f "$LOCAL_BINARY" ] || die "--binary: $LOCAL_BINARY not found"
	[ "$REQUIRE_PROVENANCE" = "false" ] || die "--require-provenance cannot verify a local --binary"
	warn "installing local binary $LOCAL_BINARY without verification"
	cp "$LOCAL_BINARY" "$TMP/$ASSET"
else
	info "Downloading $ASSET ($VERSION)"
	fetch "$BASE/$ASSET" "$TMP/$ASSET"
	fetch "$BASE/checksums.txt" "$TMP/checksums.txt"

	info "Verifying checksum"
	EXPECTED="$(awk -v f="$ASSET" '$2 == f || $2 == "*" f { print $1 }' "$TMP/checksums.txt")"
	[ -n "$EXPECTED" ] || die "no checksum for $ASSET in checksums.txt"
	if command -v sha256sum >/dev/null 2>&1; then
		ACTUAL="$(sha256sum "$TMP/$ASSET" | awk '{print $1}')"
	else
		ACTUAL="$(shasum -a 256 "$TMP/$ASSET" | awk '{print $1}')"
	fi
	[ "$EXPECTED" = "$ACTUAL" ] || die "checksum mismatch for $ASSET"

	# The checksum comes from the same release as the binary; the build
	# attestation additionally proves the binary was built by this
	# repository's release workflow.
	if command -v gh >/dev/null 2>&1 && gh auth status >/dev/null 2>&1; then
		info "Verifying build provenance"
		gh attestation verify "$TMP/$ASSET" --repo "$REPO" \
			--signer-workflow "$REPO/.github/workflows/release.yml" >/dev/null ||
			die "build provenance verification failed for $ASSET"
	elif [ "$REQUIRE_PROVENANCE" = "true" ]; then
		die "--require-provenance needs an authenticated gh CLI (gh auth login)"
	else
		warn "gh CLI not available: skipped build provenance verification (checksum verified)"
	fi
fi

install -m 0755 -o root -g root "$TMP/$ASSET" "$BIN"
info "Installed $("$BIN" version) to $BIN"

# Service account: created and owned by this installer, never reused.
if ! id "$USER_NAME" >/dev/null 2>&1; then
	info "Creating system user $USER_NAME"
	useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$USER_NAME"
	install -d -m 0700 "$STATE_DIR"
	echo "$USER_NAME" >"$USER_MARKER"
elif [ ! -f "$USER_MARKER" ]; then
	die "user $USER_NAME exists but was not created by this installer"
fi
install -d -m 0750 -o root -g "$USER_NAME" "$CONF_DIR"

# On upgrade keep the previous private-targets setting unless overridden.
# It is recorded in the installer state so it survives a missing unit file.
if [ -z "$ALLOW_PRIVATE" ]; then
	ALLOW_PRIVATE="false"
	if [ -f "$PRIVATE_SETTING" ]; then
		[ "$(cat "$PRIVATE_SETTING")" = "true" ] && ALLOW_PRIVATE="true"
	elif [ -f "$UNIT" ] && grep -q '^Environment=SIGNAL_ALLOW_PRIVATE_TARGETS=true$' "$UNIT"; then
		ALLOW_PRIVATE="true"
	fi
fi
install -d -m 0700 "$STATE_DIR"
echo "$ALLOW_PRIVATE" >"$PRIVATE_SETTING"

info "Writing systemd unit"
cat >"$TMP/signal-agent.service" <<EOF
[Unit]
Description=Signal monitoring agent
Documentation=https://github.com/$REPO
After=network-online.target
Wants=network-online.target

[Service]
User=$USER_NAME
Group=$USER_NAME
Environment=SIGNAL_CREDENTIALS_FILE=$CRED_FILE
Environment=SIGNAL_ALLOW_PRIVATE_TARGETS=$ALLOW_PRIVATE
ExecStart=$BIN
Restart=always
RestartSec=5

# Hardening: the agent only needs outbound network access.
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
ProtectProc=invisible
ProcSubset=pid
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RemoveIPC=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources
UMask=0077

[Install]
WantedBy=multi-user.target
EOF
install -m 0644 -o root -g root "$TMP/signal-agent.service" "$UNIT"
systemctl daemon-reload

if [ "$MODE" = "install" ]; then
	info "Enrolling with $SERVER"
	set -- -server "$SERVER" -out "$CRED_FILE"
	[ -z "$NAME" ] || set -- "$@" -name "$NAME"
	[ "$INSECURE_HTTP" = "false" ] || set -- "$@" -insecure-http
	# The token goes through the environment, not argv.
	SIGNAL_ENROLL_TOKEN="$TOKEN" "$BIN" enroll "$@"
	TOKEN=""
	chown root:"$USER_NAME" "$CRED_FILE"
	chmod 0640 "$CRED_FILE"
fi

systemctl enable signal-agent.service >/dev/null
systemctl restart signal-agent.service
info "signal-agent is running. Logs: journalctl -u signal-agent -f"
