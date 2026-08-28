#!/usr/bin/env bash
# deploy.sh -- build, ship, and (re)start the arclamp service on the Pi.
#
# Pipeline:
#   1. produce binaries for the Pi (local build, or --pi-build directly on the Pi)
#   2. verify the Pi's glibc can run the dynamically-linked sandbox; if not, build on-Pi
#   3. push config (lights/radios/tokens/prelude from backend/deploy) + binaries to /opt/arclamp
#   4. run scripts/setup-pi.sh if --setup (or ensure dirs exist)
#   5. restart (or start) the systemd unit and wait for readiness
#
# Building strategy:
#   'arclamp' and 'radioctl' are pure Go and cross-compile cleanly. 'sandbox' links
#   v8go through cgo and is dynamically linked against the build host's glibc; if the
#   Pi's glibc is older, that binary will not run there. deploy.sh auto-detects the
#   mismatch and falls back to compiling on the Pi. Pass --pi-build to force the
#   on-Pi build (safest; needed whenever the Pi runs an older distro than this box).
#
# Usage:
#   scripts/deploy.sh                # local build + push + restart (fast path)
#   scripts/deploy.sh --pi-build     # compile the Go tree directly on the Pi
#   scripts/deploy.sh --setup        # also run the full environment prep first
#   scripts/deploy.sh --no-restart   # push config/binaries, do not touch the service
#   scripts/deploy.sh --dry-run      # print the plan, run nothing
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/env.sh
source "$SCRIPT_DIR/env.sh"

PI_BUILD=0
DO_SETUP=0
DO_RESTART=1
DRY=0
for arg in "$@"; do
	case "$arg" in
		--pi-build)   PI_BUILD=1 ;;
		--setup)      DO_SETUP=1 ;;
		--no-restart|--skip-restart) DO_RESTART=0 ;;
		--dry-run)    DRY=1 ;;
		--help|-h)    sed -n '2,31p' "$0"; exit 0 ;;
		*)            echo "unknown option: $arg" >&2; exit 2 ;;
	esac
done

log()  { echo "==> $*"; }
warn() { echo "  !! $*"; }

# ---- dry-run: report the plan and stop (no build, no remote, no side effects) --
if (( DRY )); then
	log "[dry-run] deploying to $PI_HOST (user=$PI_SSH_USER, root=$PI_ROOT)"
	(( PI_BUILD )) \
		&& log "  step 1: compile the Go tree on the Pi (--pi-build)" \
		|| log "  step 1: scripts/build.sh locally + glibc-compat check"
	(( DO_SETUP )) \
		&& log "  step 2: scripts/setup-pi.sh (dirs, user, toolchain, systemd unit)" \
		|| log "  step 2: ensure /opt/arclamp dirs exist on the Pi"
	log "  step 3: ship lights/radios/tokens/prelude + binaries to $PI_ROOT"
	(( DO_RESTART )) \
		&& log "  step 4: systemctl restart $SERVICE_NAME, wait on :8080" \
		|| log "  step 4: (restart skipped)"
	log "done -- nothing was built or transferred."
	exit 0
fi

log "deploying to $PI_HOST (user=$PI_SSH_USER)"
pi_ssh 'true' || die "cannot reach $PI_SSH_USER@$PI_HOST"

# ---------------------------------------------------------------------------
# 1) Obtain binaries
# ---------------------------------------------------------------------------
need_pi_build=0
if (( PI_BUILD )); then
	need_pi_build=1
else
	log "Building locally"
	"$SCRIPT_DIR/build.sh"

	# glibc compatibility check for the sandbox binary
	local_glibc="$(ldd --version 2>/dev/null | awk 'NR==1{print $NF}')"
	pi_glibc="$(pi_ssh 'ldd --version 2>/dev/null | awk '\''NR==1{print $NF}'\''')"
	log "host glibc=$local_glibc   pi glibc=$pi_glibc"

	# Version string-compare; a lower Pi glibc cannot run the host-built sandbox.
	if [[ -n "$pi_glibc" && -n "$local_glibc" && "$local_glibc" > "$pi_glibc" ]]; then
		warn "Pi glibc ($pi_glibc) older than this host's ($local_glibc);"
		warn "falling back to an on-Pi build."
		need_pi_build=1
	fi
fi

if (( need_pi_build )); then
	log "building on the Pi (glibc-safe)"
	if ! command -v rsync >/dev/null 2>&1; then
		die "rsync is required for --pi-build"
	fi
	pi_remote "mkdir -p $PI_ROOT/.build"
	rsync -a --delete --exclude 'bin' \
		"$BACKEND_DIR/" "$PI_SSH_USER@$PI_HOST:$PI_ROOT/.build/backend/"
	pi_remote "bash -lc 'cd $PI_ROOT/.build/backend && \
		CGO_ENABLED=1 go build -o $PI_BIN/arclamp  ./cmd/arclamp && \
		CGO_ENABLED=1 go build -o $PI_BIN/sandbox  ./cmd/sandbox && \
		CGO_ENABLED=1 go build -o $PI_BIN/radioctl ./cmd/radioctl'"
	PI_BINARIES_DONE=1
fi

# ---------------------------------------------------------------------------
# 2) environment prep
# ---------------------------------------------------------------------------
if (( DO_SETUP )); then
	"$SCRIPT_DIR/setup-pi.sh"
else
	# minimal fallback: ensure install dirs exist
	pi_remote "install -d -o root -g root -m 0755 $PI_ROOT $PI_BIN $PI_ETC"
	pi_remote "install -d -o $APP_USER -g $APP_GROUP -m 0775 $PI_RUN"
fi

# ---------------------------------------------------------------------------
# 3) ship config + binaries
# ---------------------------------------------------------------------------
log "shipping config -> $PI_ETC"
for f in lights.json radios.json prelude.js auth.json; do
	[[ -f "$STAGING_DIR/$f" ]] || die "missing staged config: $STAGING_DIR/$f"
	pi_cp "$STAGING_DIR/$f" "$PI_SSH_USER@$PI_HOST:/tmp/$f"
	pi_remote "install -o root -g root -m 0644 /tmp/$f $PI_ETC/$f"
done

# service_tokens.json is the *live* auth registry (minted/revoked on the Pi,
# re-read on SIGHUP). Shipping it would clobber tokens minted at runtime, so we
# only install it when no registry exists yet (first deployment / fresh root).
if ! pi_ssh "test -s $PI_ETC/service_tokens.json"; then
	log "    seeding service_tokens.json (no registry present yet)"
	pi_cp "$STAGING_DIR/service_tokens.json" "$PI_SSH_USER@$PI_HOST:/tmp/svc.tokens"
	pi_remote "install -o root -g root -m 0600 /tmp/svc.tokens $PI_ETC/service_tokens.json"
else
	log "    keeping existing service_tokens.json on the Pi ($PI_ETC/service_tokens.json)"
fi

# token.key is the registry signing key, minted on THIS machine by
# scripts/convert-tokens.sh: the seeded registry above is integrity-signed
# with it, so the Pi must hold the same key. Like the registry it is only
# installed when the Pi has none (first deployment / fresh root). The
# plaintext tokens themselves NEVER leave this machine — the Pi holds only
# the hash registry (and this key, which it needs to verify).
if ! pi_ssh "test -s $PI_ETC/token.key"; then
	KEY_SRC="$BACKEND_DIR/config/dev/token.key"
	[[ -f "$KEY_SRC" ]] || die "missing local signing key: $KEY_SRC (run scripts/convert-tokens.sh first)"
	log "    seeding token.key (no key present yet)"
	pi_cp "$KEY_SRC" "$PI_SSH_USER@$PI_HOST:/tmp/token.key"
	pi_remote "install -o root -g $APP_GROUP -m 0640 /tmp/token.key $PI_ETC/token.key"
else
	log "    keeping existing token.key on the Pi ($PI_ETC/token.key)"
fi

if [[ "${PI_BINARIES_DONE:-0}" != 1 ]]; then
	log "shipping binaries -> $PI_BIN"
	for b in arclamp sandbox radioctl; do
		[[ -f "$LOCAL_BIN/$b" ]] || die "missing built binary: $LOCAL_BIN/$b (run scripts/build.sh)"
		pi_cp "$LOCAL_BIN/$b" "$PI_SSH_USER@$PI_HOST:/tmp/$b"
		pi_remote "install -o root -g root -m 0755 /tmp/$b $PI_BIN/$b"
	done
else
	log "binaries were built on the Pi already ($PI_BIN)"
fi

# ---------------------------------------------------------------------------
# 4) restart + readiness
# ---------------------------------------------------------------------------
if (( DO_RESTART )); then
	log "restarting service"
	pi_remote "systemctl daemon-reload"
	pi_remote "systemctl enable $SERVICE_NAME" || true
	pi_remote "systemctl restart $SERVICE_NAME"
	up=0
	# Every HTTP route requires auth, so probe readiness via TCP connect on the
	# listen port plus an active unit -- no token needed.
	for _ in $(seq 1 20); do
		if pi_ssh "systemctl is-active $SERVICE_NAME 2>/dev/null | grep -q active && (timeout 2 bash -c 'exec 3<>/dev/tcp/127.0.0.1/8080') 2>/dev/null"; then
			up=1; break
		fi
		sleep 1
	done
	if (( up )); then
		log "service is up and accepting connections on :8080"
	else
		warn "service did not come up within 20s; recent logs:"
		pi_remote "journalctl -u $SERVICE_NAME --no-pager -n 40 || true"
		pi_remote "systemctl status $SERVICE_NAME --no-pager || true"
	fi
else
	log "(restart skipped; config/binaries staged)"
fi

log "deploy complete."
exit 0