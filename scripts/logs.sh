#!/usr/bin/env bash
# logs.sh -- tail/debug the arclamp service logs on the Pi, from here.
#
# The backend writes JSON logs to stdout (captured by journald) and appends an
# audit.log inside the service run dir. This wrapper gives live, greppable,
# follow-able views over ssh.
#
# Usage:
#   scripts/logs.sh                        # follow journal logs live (default)
#   scripts/logs.sh -n 200                 # last 200 lines from the journal, then exit
#   scripts/logs.sh --grep 'text|errored'  # filter the live journal with a regex
#   scripts/logs.sh --audit                # follow the JSON audit.log
#   scripts/logs.sh --audit -n 100 --grep xyz  # last 100 matching audit lines, exit
#   scripts/logs.sh --status               # systemctl status
#   scripts/logs.sh --config               # dump the installed config on the Pi
#   scripts/logs.sh --help
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/env.sh
source "$SCRIPT_DIR/env.sh"

MODE=journal
LINES=
GRE=
AUDIT_FILE="$PI_RUN/audit.log"

while [[ $# -gt 0 ]]; do
	case "$1" in
		--journal)       MODE=journal ;;
		--audit)         MODE=audit ;;
		--status)        MODE=status ;;
		--config)        MODE=config ;;
		--grep|--match)  shift; GRE="$1" ;;
		-n)              shift; LINES="$1" ;;
		--help|-h)       sed -n '2,25p' "$0"; exit 0 ;;
		*) echo "unknown option: $1" >&2; exit 2 ;;
	esac
	shift
done

case "$MODE" in
	journal)
		cmd=(journalctl -u "$SERVICE_NAME")
		[[ -n "$LINES" ]] && cmd+=(-n "$LINES")
		[[ -n "$GRE" ]] && cmd+=(-g "$GRE")
		echo "==> journalctl -u $SERVICE_NAME ${LINES:+-n $LINES} ${GRE:+-g \"$GRE\"}"
		exec ssh "${SSH_OPTS[@]}" "$PI_SSH_USER@$PI_HOST" "sudo ${cmd[*]}"
		;;
	audit)
		echo "==> audit.log: $AUDIT_FILE"
		# Build a single remote pipeline string; avoid local array pipelines.
		if [[ -n "$LINES" ]]; then
			remote="tail -n $LINES $AUDIT_FILE"
			[[ -n "$GRE" ]] && remote="grep -E \"$GRE\" $AUDIT_FILE | tail -n $LINES"
			pi_ssh "sudo sh -c '$remote'"
		else
			# print latest lines, then follow new ones indefinitely
			if [[ -n "$GRE" ]]; then
				remote="tail -n 0 -f $AUDIT_FILE | grep -E --line-buffered \"$GRE\""
			else
				remote="tail -n 20 $AUDIT_FILE && echo '-- following --' && tail -n 0 -f $AUDIT_FILE"
			fi
			pi_ssh "sudo sh -c '$remote'"
		fi
		;;
	status)
		echo "==> service status"
		pi_remote "systemctl status $SERVICE_NAME --no-pager -l || true"
		;;
	config)
		echo "==> installed config on the Pi:"
		pi_remote "ls -l $PI_ETC && echo '--- lights.json (first 400 bytes) ---' && head -c 400 $PI_ETC/lights.json"
		;;
esac