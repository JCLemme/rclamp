#!/usr/bin/env bash
# radioctl-remote.sh -- run a radioctl command against the radio hardware on the
# Pi, from here, without sitting on the Pi's console.
#
# radioctl opens the base's USB serial (/dev/ttyACM*, group dialout) and the docs
# say to run it with the backend stopped. This wrapper ships the local radioctl
# binary if needed, optionally stops the backend, runs the command on the Pi as
# the service user (dialout), and optionally restarts the backend.
#
# Usage:
#   scripts/radioctl-remote.sh -- --base room-chief list
#   scripts/radioctl-remote.sh --no-stop -- set 1 0 0 255 255 255
#   scripts/radioctl-remote.sh --list
#
# Options (before a -- separator):
#   --stop / --no-stop       stop backend around the command (default: --stop)
#   --restart / --no-restart bring the backend back up afterwards (default: --restart)
#   --user U                 run as U on the Pi (default: $APP_USER)
#   --base NAME              append --base NAME to the radioctl args
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/env.sh
source "$SCRIPT_DIR/env.sh"

STOP=1
RESTART=1
RUN_USER="$APP_USER"
BASE=""
REMOTE_ARGS=()

while [[ $# -gt 0 ]]; do
	case "$1" in
		--stop)       STOP=1 ;;
		--no-stop)    STOP=0 ;;
		--restart)    RESTART=1 ;;
		--no-restart) RESTART=0 ;;
		--base)       shift; BASE="$1" ;;
		--user)       shift; RUN_USER="$1" ;;
		--)           shift; break ;;
		--help|-h)    sed -n '2,21p' "$0"; exit 0 ;;
		*) echo "unknown option: $1 (use -- to pass args to radioctl)" >&2; exit 2 ;;
	esac
	shift
done

REMOTE_ARGS+=("$@")
[[ -n "$BASE" ]] && REMOTE_ARGS=(--base "$BASE" "${REMOTE_ARGS[@]}")

pi_ssh 'true' || die "cannot reach $PI_SSH_USER@$PI_HOST"

# make sure radioctl exists on the Pi (ship the local binary if needed)
if ! pi_ssh "test -x $PI_BIN/radioctl"; then
	[[ -f "$LOCAL_BIN/radioctl" ]] || die "local radioctl missing ($LOCAL_BIN/radioctl); run scripts/build.sh first"
	pi_cp "$LOCAL_BIN/radioctl" "$PI_SSH_USER@$PI_HOST:/tmp/radioctl"
	pi_remote "install -o root -g root -m 0755 /tmp/radioctl $PI_BIN/radioctl"
fi

if (( STOP )); then
	echo "==> stopping backend (radioctl needs exclusive serial access)"
	pi_remote "systemctl stop $SERVICE_NAME || true"
fi

echo "==> radioctl on the Pi as $RUN_USER: ${REMOTE_ARGS[*]}"
pi_ssh "sudo -u $RUN_USER $PI_BIN/radioctl ${REMOTE_ARGS[*]}"
rc=$?
echo "==> radioctl exit: $rc"

if (( RESTART && STOP )); then
	echo "==> restarting backend"
	pi_remote "systemctl start $SERVICE_NAME || systemctl restart $SERVICE_NAME" || echo "  (backend restart reported a problem)"
fi
exit $rc