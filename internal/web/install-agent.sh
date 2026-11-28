#!/bin/sh
# Signal agent installer for Linux with systemd (Debian/Ubuntu and similar).
#
# Install and enroll:
#   curl -fsSL https://signal.example.com/install-agent.sh | sudo sh -s -- \
#     --server https://signal.example.com --token sig_enroll_...
#
# Upgrade an installed agent (keeps its credentials):
#   curl -fsSL https://signal.example.com/install-agent.sh | sudo sh -s -- --upgrade
#
# Uninstall:
#   curl -fsSL https://signal.example.com/install-agent.sh | sudo sh -s -- --uninstall
#
# Options:
#   --server URL      Signal server URL (required for a new install)
#   --token TOKEN     enrollment token from the Agents page (required for a new install)
#   --name NAME       agent name (default: hostname)
#   --version TAG     release to install, e.g. v0.2.0 (default: latest)
#   --allow-private   allow checks against private networks (private agents only)
#   --binary PATH     install this signal-agent binary instead of downloading
#                     (air-gapped hosts; you are responsible for verifying it)
#   --upgrade         replace the binary of an installed agent and restart it
#   --uninstall       stop and remove the agent (keeps nothing)
#
# What it does: downloads the signal-agent release binary from GitHub and
# verifies its SHA-256 checksum, creates the "signal-agent" system user,
# enrolls with the server (credentials in /etc/signal-agent/agent.env,
# readable only by root and the agent), and installs a hardened systemd unit.

set -eu

REPO="niklucky/signal"
BIN="/usr/local/bin/signal-agent"
CONF_DIR="/etc/signal-agent"
CRED_FILE="$CONF_DIR/agent.env"
UNIT="/etc/systemd/system/signal-agent.service"
USER_NAME="signal-agent"

SERVER=""
TOKEN=""
NAME=""
VERSION="latest"
ALLOW_PRIVATE="false"
MODE="install"
LOCAL_BINARY=""

die() { echo "error: $*" >&2; exit 1; }
info() { echo "==> $*"; }

while [ $# -gt 0 ]; do
	case "$1" in
	--server) SERVER="${2:-}"; shift 2 ;;
	--token) TOKEN="${2:-}"; shift 2 ;;
	--name) NAME="${2:-}"; shift 2 ;;
	--version) VERSION="${2:-}"; shift 2 ;;
	--allow-private) ALLOW_PRIVATE="true"; shift ;;
	--binary) LOCAL_BINARY="${2:-}"; shift 2 ;;
	--upgrade) MODE="upgrade"; shift ;;
	--uninstall) MODE="uninstall"; shift ;;
	-h | --help) sed -n '2,30p' "$0" 2>/dev/null || true; exit 0 ;;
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
	if id "$USER_NAME" >/dev/null 2>&1; then
		userdel "$USER_NAME" 2>/dev/null || true
	fi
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

case "$VERSION" in
latest) BASE="https://github.com/$REPO/releases/latest/download" ;;
v[0-9]*) BASE="https://github.com/$REPO/releases/download/$VERSION" ;;
*) die "invalid --version: $VERSION (expected latest or vX.Y.Z)" ;;
esac

if [ "$MODE" = "install" ]; then
	[ -n "$SERVER" ] || die "--server is required"
	[ -n "$TOKEN" ] || die "--token is required"
	case "$SERVER" in https://*) ;; http://*) echo "warning: --server uses plain HTTP; credentials travel unencrypted" >&2 ;; *) die "--server must start with https://" ;; esac
	case "$TOKEN" in sig_enroll_*) ;; *) die "--token must be an enrollment token (sig_enroll_...)" ;; esac
	[ ! -f "$CRED_FILE" ] || die "$CRED_FILE exists: the agent is already installed. Use --upgrade, or --uninstall first."
else
	[ -f "$CRED_FILE" ] || die "no installed agent found ($CRED_FILE missing)"
fi

fetch() { # url dest
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --proto '=https' --tlsv1.2 -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q --https-only -O "$2" "$1"
	else
		die "curl or wget is required"
	fi
}

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT INT TERM

ASSET="signal-agent-linux-$ARCH"
if [ -n "$LOCAL_BINARY" ]; then
	[ -f "$LOCAL_BINARY" ] || die "--binary: $LOCAL_BINARY not found"
	info "Using local binary $LOCAL_BINARY"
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
fi

install -m 0755 -o root -g root "$TMP/$ASSET" "$BIN"
info "Installed $("$BIN" version) to $BIN"

if [ "$MODE" = "upgrade" ]; then
	systemctl restart signal-agent.service
	info "Restarted signal-agent"
	exit 0
fi

if ! id "$USER_NAME" >/dev/null 2>&1; then
	info "Creating system user $USER_NAME"
	useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$USER_NAME"
fi
install -d -m 0750 -o root -g "$USER_NAME" "$CONF_DIR"

info "Enrolling with $SERVER"
set -- -server "$SERVER" -out "$CRED_FILE"
[ -z "$NAME" ] || set -- "$@" -name "$NAME"
# The token goes through the environment, not argv, so other users cannot
# read it from the process list.
SIGNAL_ENROLL_TOKEN="$TOKEN" "$BIN" enroll "$@"
chown root:"$USER_NAME" "$CRED_FILE"
chmod 0640 "$CRED_FILE"

info "Installing systemd unit"
cat >"$UNIT" <<EOF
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
systemctl daemon-reload
systemctl enable --now signal-agent.service
info "signal-agent is running. Logs: journalctl -u signal-agent -f"
