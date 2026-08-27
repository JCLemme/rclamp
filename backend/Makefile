# arclamp backend Makefile
# Dev workflow: `make run` starts the server against config/dev/ with a
# prebuilt sandbox. Production config lives one dir up in deploy/ and is
# shipped via scripts/deploy.sh (do not run scripts/ from here).

BIN := bin
GO  := go

.PHONY: run build test vet clean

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

vet:
	$(GO) vet ./...

clean:
	rm -rf $(BIN)
	rm -f config/dev/audit.log
