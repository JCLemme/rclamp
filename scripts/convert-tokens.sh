#!/usr/bin/env bash
# convert-tokens.sh -- migrate the token registry to the v2 format and mint a
# fresh operator token + a demo token.
#
# PURPOSE
#   The v1 registry stored only {name, sha256, created_at, expires_at}. v2 adds
#   claims (permissions, tags), mint history (minted_by/minted_at), a per-token
#   id, soft-revocation, and an HMAC integrity field over each entry. v1 entries
#   cannot be carried forward (they have no integrity binding and no stable id),
#   so this script DROPS the existing registry and starts fresh.
#
# WHAT IT DOES
#   1. sanity-checks inputs (server NOT running; files exist)
#   2. deletes the old service_tokens.json
#   3. generates a fresh token signing key (token.key) unless one exists
#   4. mints the operator token (full access -> can mint via the API) using the
#      CLI, and saves the plaintext to the machine-local secrets file
#   5. mints the demo token (full access) and appends it to the same secrets file
#
# SAFETY
#   - NEVER run while the server is running (it holds the registry in memory and
#     would overwrite your new mint on the next write).
#   - PLAINTEXT NEVER LEAVES THIS MACHINE: the op/demo tokens are saved only to
#     the secrets file here (chmod 0600, GITIGNORED — .gitignore: tokens.secrets).
#     What ships to the Pi on first deploy is the HASH registry (service_tokens.json)
#     plus the matching signing key (token.key); the plaintext tokens do not go
#     with them.
#   - Only the CLI's mint path touches the registry; no network, no deploy.
#
# USAGE
#   scripts/convert-tokens.sh                # ops + demo tokens, save to backend/config/dev/tokens.secrets
#   scripts/convert-tokens.sh --ops-only     # only the ops token (for re-runs)
#   scripts/convert-tokens.sh --output FILE  # secrets file path override
#   scripts/convert-tokens.sh --dry-run      # print the plan, change nothing
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BACKEND_DIR="${BACKEND_DIR:-$(cd "$SCRIPT_DIR/.." && pwd)/backend}"

OPS_ONLY=0
DRY=0
SECRETS_FILE="${SECRETS_FILE:-$BACKEND_DIR/config/dev/tokens.secrets}"
REGISTRY="$BACKEND_DIR/config/dev/service_tokens.json"
KEY_FILE="$BACKEND_DIR/config/dev/token.key"
BIN="$BACKEND_DIR/bin/arclamp"

for arg in "$@"; do
	case "$arg" in
		--ops-only) OPS_ONLY=1 ;;
		--dry-run) DRY=1 ;;
		--output) die "--output requires a path; pass --output FILE" ;;
		--output=*) SECRETS_FILE="${arg#--output=}" ;;
		*) die "unknown arg $arg (see header)" ;;
	esac
done

log()  { echo "==> $*"; }
warn() { echo "  !! $*"; }
die()  { echo "ERROR: $*" >&2; exit 1; }

[[ -x "$BIN" ]] || die "arclamp binary missing at $BIN (run: make build)"
[[ -f "$REGISTRY" ]] || die "registry missing at $REGISTRY"

if (( DRY )); then
	log "dry run: would"
	log "  - delete $REGISTRY (old v1 registry)"
	log "  - generate token signing key at $KEY_FILE"
	log "  - mint ops token via CLI -> $SECRETS_FILE"
	(( OPS_ONLY )) || log "  - mint demo token via CLI -> $SECRETS_FILE"
	exit 0
fi

# Refuse to run while the server is live (in-memory registry would clobber us).
if pgrep -f "arclamp.*--config" >/dev/null 2>&1; then
	die "arclamp appears to be running (pgrep matched). Stop it before converting."
fi

log "wiping old v1 registry (no integrity binding / ids to carry forward)"
rm -f "$REGISTRY"

# Key: generate once, reuse on re-runs. Root-owned 0600.
if [[ ! -f "$KEY_FILE" ]]; then
	log "generating token signing key at $KEY_FILE"
	umask 077
	head -c 32 /dev/urandom | base64 > "$KEY_FILE"
	chmod 0600 "$KEY_FILE"
else
	warn "key already exists at $KEY_FILE — reusing (must match the server's --token-key)"
fi
[[ -s "$KEY_FILE" ]] || die "key file empty at $KEY_FILE"

mkdir -p "$(dirname "$SECRETS_FILE")"
touch "$SECRETS_FILE"
chmod 0600 "$SECRETS_FILE"
umask 077

# Ops token: full access (no permissions = everything, incl. mint). This is the
# manual bootstrap token the operator keeps — everything else mints via the API.
log "minting ops token (full access)..."
OPS_TOKEN="$("$BIN" token mint ops --tokens "$REGISTRY" --token-key "$KEY_FILE")"
OPS_LINE="ops $(date -u +%FT%TZ)"
printf '%s\n%s\n' "$OPS_LINE" "$OPS_TOKEN" >> "$SECRETS_FILE"
log "ops token saved to $SECRETS_FILE (gitignored; shown once here):"
echo "$OPS_TOKEN"

if (( ! OPS_ONLY )); then
	# Demo token: full access today (permissions are inert schema besides mint).
	log "minting demo token (full access)..."
	DEMO_TOKEN="$("$BIN" token mint demo --tokens "$REGISTRY" --token-key "$KEY_FILE")"
	DEMO_LINE="demo $(date -u +%FT%TZ)"
	printf '%s\n%s\n' "$DEMO_LINE" "$DEMO_TOKEN" >> "$SECRETS_FILE"
	log "demo token saved to $SECRETS_FILE (gitignored; shown once here):"
	echo "$DEMO_TOKEN"
else
	log "skipping demo token (--ops-only)"
fi

log "done. registry: $REGISTRY ; key: $KEY_FILE ; secrets: $SECRETS_FILE"
log "restore the server: run 'make run' (dev) or deploy (prod, when you actually deploy)."