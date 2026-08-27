# arclamp backend Makefile
# Dev workflow: `make run` starts the server against config/dev/ with a
# prebuilt sandbox. Production config lives one dir up in deploy/ and is
# shipped via scripts/deploy.sh (do not run scripts/ from here).
#
# Test gates:
#   make test       - fast unit suite (go test ./...)
#   make race       - unit suite under -race (must pass before a ship)
#   make soak       - live-misbehavior chaos soak (needs the real sandbox)
#   make soak-race  - the soak under -race
#   make fuzz       - fuzz the decoders (state/state, codec, radio COBS)
#
# The soak builds and runs many 62MB V8 sandboxes; its test-build links and
# the v8go sandbox binary land in $TMPDIR, which on this box is a small tmpfs
# that the churn exhausts ("No space left on device" mid-run). SOAK_TMPDIR
# points that at real disk. SOAK_TIME is the wall-clock budget in seconds
# (default 20).

SOAK_TIME   ?= 20
SOAK_TMPDIR ?= .soak-tmp

BIN := bin
GO  := go

.PHONY: run build test vet race soak soak-race fuzz clean

# Default: run the dev server (flags point at config/dev/, sandbox from BIN).
run:
	$(GO) run ./cmd/arclamp -config config/dev/lights.json -tokens config/dev/service_tokens.json -prelude config/dev/prelude.js -radios config/dev/radios.json -sandbox $(BIN)/sandbox -audit config/dev/audit.log

# Build all three binaries into bin/ (same layout scripts/build.sh produces).
build:
	mkdir -p $(BIN)
	$(GO) build -o $(BIN)/arclamp ./cmd/arclamp
	$(GO) build -o $(BIN)/sandbox ./cmd/sandbox
	$(GO) build -o $(BIN)/radioctl ./cmd/radioctl

test:
	$(GO) test ./...

# Whole suite under the race detector.
race:
	$(GO) test -race ./...

# Chaos soak: drives a real Manager + real sandbox processes through shader
# add/delete/move/mute/rewrite, kills, and watchdog-poisoning, asserting
# convergence and no leaks.
soak:
	mkdir -p $(CURDIR)/$(SOAK_TMPDIR)
	TMPDIR=$(CURDIR)/$(SOAK_TMPDIR) ARCLAMP_SOAK=$(SOAK_TIME)s \
		$(GO) test ./internal/scene -run '^TestChaosSoak$$' -count=1 -v

# Same soak under -race. NOTE: -race slows V8-isolate startup past the 2s
# sandboxWriteTimeout, which can itself trip the startup-respawn path; read a
# failure before trusting it as a product regression.
soak-race:
	mkdir -p $(CURDIR)/$(SOAK_TMPDIR)
	TMPDIR=$(CURDIR)/$(SOAK_TMPDIR) ARCLAMP_SOAK=$(SOAK_TIME)s \
		$(GO) test -race ./internal/scene -run '^TestChaosSoak$$' -count=1 -v

# Fuzz the state/codec/radio decoders. Run for a real budget (90s+ each)
# before ships; the seed corpora already run inside `make test` and `make race`.
fuzz:
	$(GO) test ./internal/state -run '^$$' -fuzz '^FuzzUnpack$$' -fuzztime=90s
	$(GO) test ./internal/codec -run '^$$' -fuzz '^FuzzReadFrame$$' -fuzztime=90s
	$(GO) test ./internal/radio -run '^$$' -fuzz '^FuzzCobs$$' -fuzztime=90s

vet:
	$(GO) vet ./...

clean:
	rm -rf $(BIN) $(SOAK_TMPDIR)
	rm -f config/dev/audit.log