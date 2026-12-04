GO ?= go
CARGO ?= cargo
GUEST_TARGET ?= $(shell uname -m)-unknown-linux-musl
GUEST_CARGO_DIR := $(abspath cmd/sbox-guest/target)
GUEST_MANIFEST = cmd/sbox-guest/Cargo.toml
GUEST_QUALIFICATION_BIN ?= $(GUEST_CARGO_DIR)/qualification/sbox-guest
FLAGS = -trimpath -buildvcs=false

.PHONY: all build web guest guest-qualification test check-deps check clean

all: build

web:
	npm --prefix web ci
	npm --prefix web run typecheck
	npm --prefix web run build

build: web guest
	mkdir -p bin
	CGO_ENABLED=1 $(GO) build $(FLAGS) -tags 'sqlite_omit_load_extension netgo osusergo' -ldflags '-s -w -linkmode external -extldflags -static' -o bin/sboxd ./cmd/sboxd
	CGO_ENABLED=0 $(GO) build $(FLAGS) -ldflags '-s -w' -o bin/sbx ./cmd/sbx
	CGO_ENABLED=0 $(GO) build $(FLAGS) -ldflags '-s -w' -o bin/sbox-mcp ./cmd/sbox-mcp

guest:
	$(CARGO) build --locked --release --manifest-path "$(GUEST_MANIFEST)" --target "$(GUEST_TARGET)" --target-dir "$(GUEST_CARGO_DIR)/production"
	install -D -m 0755 "$(GUEST_CARGO_DIR)/production/$(GUEST_TARGET)/release/sbox-guest" bin/sbox-guest

guest-qualification:
	$(CARGO) build --locked --release --features qualification --manifest-path "$(GUEST_MANIFEST)" --target "$(GUEST_TARGET)" --target-dir "$(GUEST_CARGO_DIR)/qualification"
	install -D -m 0755 "$(GUEST_CARGO_DIR)/qualification/$(GUEST_TARGET)/release/sbox-guest" "$(GUEST_QUALIFICATION_BIN)"

test:
	$(GO) test -race ./...

check-deps:
	deploy/prepare-host.sh --check

check:
	scripts/verify_acceptance.sh

clean:
	rm -rf bin
