#!/usr/bin/env bash
# build.sh -- build the arclamp backend binaries.
#
# Builds the three Go commands (arclamp, sandbox, radioctl) into $LOCAL_BIN
# (backend/bin by default). Both this workspace and the Pi are linux/arm64, so a
# *native* build here already produces binaries for the Pi.
#
# The sandbox binary links v8go via cgo and is dynamically linked against glibc,
# so it must be built on (or for) a host whose glibc the Pi can satisfy. Native
# build is fine for the same distro; see scripts/deploy.sh for the Pi glibc check
# that falls back to building directly on the Pi.
#
# Usage:
#   scripts/build.sh                 # build all three commands (incremental)
#   scripts/build.sh arclamp         # build just one command
#   scripts/build.sh --clean         # wipe prior build output first
#   scripts/build.sh --release       # strip debug info (smaller), no -race
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/env.sh
source "$SCRIPT_DIR/env.sh"

GO="go"
COMMANDS=(arclamp sandbox radioctl)

# Only the native arch is guaranteed here; this is arm64 on both host and Pi.
# Set GOOS/GOARCH explicitly so the script also works on a dev mac/laptop if
# the caller overrides them.
export GOOS="${GOOS:-linux}"
export GOARCH="${GOARCH:-arm64}"

clean=0
release=0
targets=()

for arg in "$@"; do
	case "$arg" in
		--clean) clean=1 ;;
		--release) release=1 ;;
		--help|-h)
			echo "Usage: $0 [--clean] [--release] [cmd ...]"
			exit 0
			;;
		-*) echo "unknown option: $arg" >&2; exit 2 ;;
		*) targets+=("$arg") ;;
	esac
done

if ((clean)); then
	rm -rf "$LOCAL_BIN"
fi
mkdir -p "$LOCAL_BIN"

if (( ${#targets[@]} == 0 )); then
	targets=("${COMMANDS[@]}")
fi

echo "==> Building ${targets[*]} for ${GOOS}/${GOARCH}"
for cmd in "${targets[@]}"; do
	case "$cmd" in
		arclamp|sandbox|radioctl)
			out="$LOCAL_BIN/$cmd"
			flags=(-buildvcs=false)
			if (( release )); then
				flags+=(-ldflags="-s -w" -trimpath)
			fi
			pushd "$BACKEND_DIR" >/dev/null
			echo "    build ./cmd/$cmd -> $out"
			"$GO" build "${flags[@]}" -o "$out" "./cmd/$cmd"
			popd >/dev/null
			;;
		*)
			echo "unknown command '${cmd}' (want: ${COMMANDS[*]})" >&2
			exit 2
			;;
	esac
done

echo "=> done. artifacts in: $LOCAL_BIN"
ls -lh "$LOCAL_BIN"/* 2>/dev/null | awk '{print "   " $5 "  " $9}'