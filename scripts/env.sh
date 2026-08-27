#!/usr/bin/env bash
# env.sh -- shared configuration for the arclamp deployment scripts (sourced, not run).
#
# Every value below can be overridden from the environment when invoking a script,
# e.g.  PI_HOST=somewhere scripts/deploy.sh   or   PI_SSH_USER=root scripts/logs.sh
set -euo pipefail

# --- Pi connectivity ---------------------------------------------------------
# PI_HOST is resolved on the tailnet (100.98.36.31 / "arclight").
PI_HOST="${PI_HOST:-arclight}"
# SSH login user on the Pi. Must be able to use sudo non-interactively.
# Set PI_SSH_USER=root if root login is enabled.
PI_SSH_USER="${PI_SSH_USER:-recurse}"

# --- On-Pi install layout -------------------------------------------------------
PI_ROOT="${PI_ROOT:-/opt/arclamp}"
PI_BIN="$PI_ROOT/bin"        # installed binaries (arclamp, sandbox, radioctl)
PI_ETC="$PI_ROOT/etc"        # shipped config: lights.json, radios.json, service_tokens.json, prelude.js
PI_RUN="$PI_ROOT/run"        # service working dir; audit.log & runtime files land here

# --- Service identity --------------------------------------------------------------
APP_USER="${APP_USER:-arclamp}"   # dedicated unprivileged service account on the Pi
APP_GROUP="${APP_GROUP:-dialout}"  # group owning /dev/ttyACM* on RPi OS -> serial radio access
SERVICE_NAME="${SERVICE_NAME:-arclamp}"
SYSTEMD_UNIT="/etc/systemd/system/$SERVICE_NAME.service"

# --- Local repo paths ------------------------------------------------------------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
BACKEND_DIR="$REPO_ROOT/backend"
LOCAL_BIN="$BACKEND_DIR/bin"               # build.sh places artifacts here
STAGING_DIR="$REPO_ROOT/deploy"          # source of the 4 shipped config files

# --- Remote helpers --------------------------------------------------------------
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=accept-new)

# pi_ssh: run a command on the Pi (BatchMode -> never hang on a password prompt).
pi_ssh() {
	ssh "${SSH_OPTS[@]}" "$PI_SSH_USER@$PI_HOST" "$@"
}
# pi_remote: run a command on the Pi under sudo.
pi_remote() {
	ssh "${SSH_OPTS[@]}" "$PI_SSH_USER@$PI_HOST" "sudo $*"
}
# pi_cp: copy file(s) up to the Pi.
pi_cp() {
	scp "${SSH_OPTS[@]}" "$@"
}

# die: print to stderr and exit non-zero.
die() { echo "ERROR: $*" >&2; exit 1; }