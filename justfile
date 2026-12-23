# ontos development tasks.
#
# This file names commands; CLAUDE.md holds the reasons. Keep it that way.

set shell := ["bash", "-euo", "pipefail", "-c"]

# List the recipes.
default:
    @just --list

# gofmt and shfmt, writing.
format:
    gofmt -w .
    shfmt -i 2 -w scripts/setup.sh scripts/cloud-setup.sh

# gofmt and shfmt without writing.
format-check:
    @test -z "$(gofmt -l .)" || { gofmt -l .; echo "gofmt: the files above need formatting"; exit 1; }
    shfmt -i 2 -d scripts/setup.sh scripts/cloud-setup.sh

# go vet.
check:
    go vet ./...

# golangci-lint, then shellcheck on the setup scripts.
lint:
    golangci-lint run ./...
    shellcheck -s bash scripts/setup.sh scripts/cloud-setup.sh

# go test.
test *ARGS:
    go test ./... {{ARGS}}

# Build ~/.local/bin/ontos and link the skills (after a Go edit or a git pull).
install:
    ./scripts/setup.sh

# Everything CI runs, in CI's order.
ci: format-check lint check test

# nix flake update, then re-pin go.mod to the flake's Go.
bump-toolchain:
    #!/usr/bin/env bash
    set -euo pipefail
    nix flake update
    v=$(nix develop -c go env GOVERSION)
    nix develop -c go mod edit -go="${v#go}"
    echo "pinned go ${v#go} -- now run: direnv reload"
