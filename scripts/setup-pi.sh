#!/usr/bin/env bash
# setup-pi.sh -- one-time (idempotent) environment preparation on the Raspberry Pi.
#
# Creates the dedicated service account, the install layout under /opt/arclamp,
# ensures the Go/gcc toolchain needed for on-Pi builds, and installs the systemd
# unit. Safe to run repeatedly. Does NOT build or deploy anything, and does not
# restart the service.
#
# Requires passwordless sudo for $PI_SSH_USER (or set PI_SSH_USER=root with root
# ssh enabled).
#
# Usage: scripts/setup-pi.sh
#   PI_SSH_USER=root scripts/setup-pi.sh
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/env.sh
source "$SCRIPT_DIR/env.sh"

SHELL_UNIT="$SCRIPT_DIR/systemd/$SERVICE_NAME.service"
[[ -f "$SHELL_UNIT" ]] || die "missing unit template: $SHELL_UNIT"

echo "==> Preparing $PI_HOST for arclamp (ssh user: $PI_SSH_USER)"

# 1) Dedicated service account (idempotent) --------------------------------------
if ! pi_ssh "id -u $APP_USER >/dev/null 2>&1"; then
	echo "    creating service user: $APP_USER"
	pi_remote "useradd --system --shell /usr/sbin/nologin --no-create-home $APP_USER"
fi
# dialout owns /dev/ttyACM* on RPi OS -> grants the radio serial to the service.
pi_remote "usermod -aG dialout $APP_USER"

# 2) Install directory tree (user now exists) ------------------------------------
pi_remote "install -d -o root -g root -m 0755 $PI_ROOT $PI_BIN $PI_ETC"
pi_remote "install -d -o $APP_USER -g dialout -m 0775 $PI_RUN"

# 3) Go/gcc toolchain for on-Pi builds (deploy.sh falls back on glibc mismatch) --
# Idempotent: only installs when missing.
have_go="$(pi_ssh 'command -v go || true')"
if [[ -z "$have_go" ]]; then
	echo "    installing golang-go + gcc (needed for on-Pi compilation)"
	pi_remote "bash -c 'apt-get update -qq && apt-get install -y -qq golang-go gcc rsync'"
else
	echo "    go toolchain present: $have_go"
fi

# 4) token signing key --------------------------------------------------------------
# The registry is minted on the DEV machine (scripts/convert-tokens.sh) and
# seeded by scripts/deploy.sh on first deploy, so the Pi must NOT generate its
# own key — a different key would fail the integrity check on every seeded
# token. deploy.sh installs it (root:arclamp 0640) before the service starts.
echo "    token signing key ships from the dev machine on first deploy (scripts/deploy.sh)"

# 5) systemd unit -----------------------------------------------------------------
echo "    installing unit: $SYSTEMD_UNIT"
pi_cp "$SHELL_UNIT" "$PI_SSH_USER@$PI_HOST:/tmp/$SERVICE_NAME.service"
pi_remote "install -o root -g root -m 0644 /tmp/$SERVICE_NAME.service $SYSTEMD_UNIT"
pi_remote "systemctl daemon-reload"

echo "=> Pi prepared. Next: scripts/deploy.sh to build, ship, and start."