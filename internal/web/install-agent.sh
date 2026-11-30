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
#   --browser             run browser checks: installs Chromium (Debian) or uses an
#                         existing Chromium/Google Chrome, and relaxes the unit's
#                         hardening as far as Chromium's sandbox and JIT need
#   --no-browser          turn browser checks off again (with --upgrade)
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
BROWSER_SETTING="$STATE_DIR/browser"
AGENT_HOME="/var/lib/signal-agent"
INSTALL_LOCK="$STATE_DIR/lock"
UNIT="/etc/systemd/system/signal-agent.service"
USER_NAME="signal-agent"

SERVER=""
TOKEN=""
TOKEN_FILE=""
NAME=""
VERSION="latest"
ALLOW_PRIVATE=""
BROWSER=""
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
	--browser) BROWSER="true"; shift ;;
	--no-browser) BROWSER="false"; shift ;;
	--require-provenance) REQUIRE_PROVENANCE="true"; shift ;;
	--binary) LOCAL_BINARY="${2:-}"; shift 2 ;;
	--insecure-http) INSECURE_HTTP="true"; shift ;;
	--upgrade) MODE="upgrade"; shift ;;
	--uninstall) MODE="uninstall"; shift ;;
	-h | --help) sed -n '2,44p' "$0" 2>/dev/null || true; exit 0 ;;
	*) die "unknown option: $1" ;;
	esac
done

[ "$(id -u)" -eq 0 ] || die "run as root (sudo)"
[ "$(uname -s)" = "Linux" ] || die "only Linux is supported"
command -v systemctl >/dev/null 2>&1 || die "systemd is required"

# One installer run at a time: overlapping runs could rewrite each other's
# unit (e.g. enable private targets on a shared agent). mkdir is atomic; a
# lock left by a dead process is taken over.
install -d -m 0700 "$STATE_DIR"
if ! mkdir "$INSTALL_LOCK" 2>/dev/null; then
	OWNER="$(cat "$INSTALL_LOCK/pid" 2>/dev/null || true)"
	if [ -n "$OWNER" ] && kill -0 "$OWNER" 2>/dev/null; then
		die "another installer run is in progress (pid $OWNER)"
	fi
	warn "taking over a stale installer lock"
fi
echo $$ >"$INSTALL_LOCK/pid"
release_install_lock() { rm -f "$INSTALL_LOCK/pid"; rmdir "$INSTALL_LOCK" 2>/dev/null || true; }
trap 'release_install_lock' EXIT
trap 'exit 130' INT TERM

# The account marker records "pending" before useradd and the account's uid
# after it. Only an account whose uid matches the marker is ours.
our_user() {
	[ -f "$USER_MARKER" ] && id "$USER_NAME" >/dev/null 2>&1 &&
		[ "$(cat "$USER_MARKER")" = "uid=$(id -u "$USER_NAME")" ]
}
check_user() {
	if id "$USER_NAME" >/dev/null 2>&1 && ! our_user; then
		if [ -f "$USER_MARKER" ] && [ "$(cat "$USER_MARKER")" = "pending" ]; then
			die "user $USER_NAME exists but an earlier install was interrupted while creating it; verify the account, then remove it (userdel $USER_NAME) or the marker ($USER_MARKER) and rerun"
		fi
		die "user $USER_NAME exists but was not created by this installer; refusing to give it the agent's credentials"
	fi
}

uninstall() {
	info "Stopping and removing signal-agent"
	systemctl disable --now signal-agent.service 2>/dev/null || true
	rm -f "$UNIT" "$BIN"
	rm -rf "$CONF_DIR"
	systemctl daemon-reload
	# Only remove the account if this installer created it.
	if our_user; then
		if ! userdel "$USER_NAME"; then
			die "could not remove user $USER_NAME; rerun --uninstall after fixing that"
		fi
	fi
	rm -rf "$AGENT_HOME"
	rm -f "$USER_MARKER" "$PRIVATE_SETTING" "$BROWSER_SETTING"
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

# Release tags: the same grammar as .github/workflows/release.yml.
TAG_RE='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$'
valid_tag() {
	case "$1" in
	*[!0-9A-Za-z.-]* | "") return 1 ;; # one line, no '/', no spaces
	esac
	printf '%s\n' "$1" | grep -Eq "$TAG_RE"
}
if [ "$VERSION" != "latest" ] && ! valid_tag "$VERSION"; then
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
		# [ -r /dev/tty ] can succeed without a controlling terminal; opening
		# it is the real test.
		(: </dev/tty) 2>/dev/null || die "no terminal to prompt for the token; use --token-file"
		TTY_STATE="$(stty -g </dev/tty)" || die "cannot read terminal settings; use --token-file"
		restore_tty() { stty "$TTY_STATE" </dev/tty 2>/dev/null || true; }
		trap 'restore_tty; release_install_lock' EXIT
		trap 'exit 130' INT TERM
		stty -echo </dev/tty || die "cannot disable terminal echo; use --token-file"
		printf "Enrollment token (from the Agents page): " >/dev/tty
		read -r TOKEN </dev/tty || true
		restore_tty
		trap 'release_install_lock' EXIT
		printf "\n" >/dev/tty
	fi
	case "$TOKEN" in sig_enroll_*) ;; *) die "expected an enrollment token (sig_enroll_...)" ;; esac
	# Fail early if the account exists but is not ours, before spending the token.
	check_user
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
trap 'rm -rf "$TMP"; release_install_lock' EXIT
trap 'exit 130' INT TERM # exit (running the EXIT trap) instead of continuing

ASSET="signal-agent-linux-$ARCH"

# Resolve "latest" to one concrete tag, so the binary, its checksum and its
# provenance all refer to the same release.
resolve_latest() {
	url=""
	if command -v curl >/dev/null 2>&1; then
		url="$(curl -fsSI --proto '=https' --tlsv1.2 -o /dev/null -w '%{redirect_url}' "https://github.com/$REPO/releases/latest")" || return 1
	else
		url="$(wget -q --https-only --max-redirect=0 -S -O /dev/null "https://github.com/$REPO/releases/latest" 2>&1 | awk '/^  Location: /{print $2}' | tr -d '\r')"
	fi
	case "$url" in
	*/releases/tag/*) printf '%s\n' "${url##*/tag/}" ;;
	*) return 1 ;; # no published release yet
	esac
}
if [ -z "$LOCAL_BINARY" ]; then
	if [ "$VERSION" = "latest" ]; then
		VERSION="$(resolve_latest)" || die "could not find a published release of $REPO (none yet, or GitHub unreachable)"
		valid_tag "$VERSION" || die "latest release resolved to an unexpected tag: $VERSION"
	fi
	BASE="https://github.com/$REPO/releases/download/$VERSION"
fi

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
			--signer-workflow "$REPO/.github/workflows/release.yml" \
			--source-ref "refs/tags/$VERSION" >/dev/null ||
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
	# "pending" first, the uid once the account exists (see our_user).
	echo "pending" >"$USER_MARKER"
	useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$USER_NAME"
	echo "uid=$(id -u "$USER_NAME")" >"$USER_MARKER"
else
	check_user
fi
install -d -m 0750 -o root -g "$USER_NAME" "$CONF_DIR"

# On upgrade keep the previous private-targets setting unless overridden.
# It is recorded in the installer state so it survives a missing unit file.
if [ -z "$ALLOW_PRIVATE" ]; then
	ALLOW_PRIVATE="false"
	if [ "$MODE" != "upgrade" ]; then
		: # a new install never inherits a previous attempt's setting
	elif [ -f "$PRIVATE_SETTING" ]; then
		[ "$(cat "$PRIVATE_SETTING")" = "true" ] && ALLOW_PRIVATE="true"
	elif [ -f "$UNIT" ] && grep -q '^Environment=SIGNAL_ALLOW_PRIVATE_TARGETS=true$' "$UNIT"; then
		ALLOW_PRIVATE="true"
	fi
fi
install -d -m 0700 "$STATE_DIR"
echo "$ALLOW_PRIVATE" >"$PRIVATE_SETTING"

# Browser checks: kept on upgrade unless overridden, like private targets.
if [ -z "$BROWSER" ]; then
	BROWSER="false"
	if [ "$MODE" = "upgrade" ] && [ -f "$BROWSER_SETTING" ] && [ "$(cat "$BROWSER_SETTING")" = "true" ]; then
		BROWSER="true"
	fi
fi
BROWSER_BIN=""
if [ "$BROWSER" = "true" ]; then
	# Snap-packaged Chromium cannot run confined inside a system service.
	# Ubuntu ships it as /snap/bin links to /usr/bin/snap and as wrapper
	# scripts (the transitional chromium-browser package) that launch it.
	is_snap() {
		real="$(readlink -f "$1")"
		case "$1" in /snap/*) return 0 ;; esac
		case "$real" in /snap/* | */bin/snap) return 0 ;; esac
		first=""
		IFS= read -r first <"$real" 2>/dev/null || true
		case "$first" in
		'#!'*) grep -q snap "$real" && return 0 ;;
		esac
		return 1
	}
	# Every PATH entry is searched: a skipped Snap wrapper must not hide a
	# usable browser later in PATH.
	find_browser() {
		for c in chromium google-chrome-stable google-chrome chromium-browser; do
			for dir in $(printf '%s' "${PATH:-/usr/bin:/bin}" | tr ':' ' '); do
				p="$dir/$c"
				if [ ! -f "$p" ] || [ ! -x "$p" ]; then continue; fi
				is_snap "$p" && continue
				echo "$p"
				return 0
			done
		done
		return 1
	}
	if ! BROWSER_BIN="$(find_browser)"; then
		if grep -q '^ID=debian$' /etc/os-release 2>/dev/null; then
			info "Installing Chromium"
			DEBIAN_FRONTEND=noninteractive apt-get update -q
			DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends chromium fonts-liberation
			BROWSER_BIN="$(find_browser)" || die "Chromium was installed but not found"
		else
			die "--browser needs Chromium or Google Chrome (not the snap). On Ubuntu, install Google Chrome from Google's apt repository, then rerun."
		fi
	fi
	info "Browser checks enabled with $BROWSER_BIN"
fi
echo "$BROWSER" >"$BROWSER_SETTING"

# Chromium needs a writable home, JIT (writable+executable memory) and the
# namespaces of its sandbox; everything else stays as hardened as without it.
if [ "$BROWSER" = "true" ]; then
	BROWSER_ENV="Environment=SIGNAL_BROWSER=$BROWSER_BIN
Environment=HOME=$AGENT_HOME
StateDirectory=signal-agent"
	MDWE="no"
	NAMESPACES="user pid net"
	# A deny-list: Chromium's sandbox needs syscalls outside @system-service
	# (chroot, namespaces). Mounting, keyrings, io_uring, userfaultfd and
	# BPF stay blocked.
	SYSCALLS="~@clock @cpu-emulation @debug @keyring @module @obsolete @raw-io @reboot @swap mount umount2 pivot_root move_mount open_tree fsopen fsconfig fsmount fspick mount_setattr io_uring_setup io_uring_enter io_uring_register userfaultfd bpf"
else
	BROWSER_ENV=""
	MDWE="yes"
	NAMESPACES="yes"
	SYSCALLS="@system-service
SystemCallFilter=~@privileged @resources"
fi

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
$BROWSER_ENV
ExecStart=$BIN
Restart=always
RestartSec=5

# Hardening: the agent only needs outbound network access (see the
# installer for what --browser relaxes).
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
RestrictNamespaces=$NAMESPACES
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=$MDWE
RemoveIPC=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
SystemCallArchitectures=native
SystemCallFilter=$SYSCALLS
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
fi

# In both modes: an interrupted install may have left root-only credentials.
chown root:"$USER_NAME" "$CRED_FILE"
chmod 0640 "$CRED_FILE"

systemctl enable signal-agent.service >/dev/null
systemctl restart signal-agent.service
info "signal-agent is running. Logs: journalctl -u signal-agent -f"
