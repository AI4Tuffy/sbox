GO ?= go
CC ?= cc
FLAGS = -trimpath -buildvcs=false
.PHONY: all build web guest test check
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
	mkdir -p bin
	$(CC) -std=gnu11 -O2 -Wall -Wextra -Werror -pthread -static -s cmd/sbox-guest/main.c -o bin/sbox-guest
test:
	$(GO) test -race ./...
check:
	scripts/verify_acceptance.sh
