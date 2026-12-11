set shell := ["zsh", "-cu"]
export PATH := env("HOME") / "go/bin:" + env("PATH")

default:
    @just --list

fmt:
    gofmt -w .

fmt-check:
    test -z "$(gofmt -l .)"

vet:
    go vet ./...

lint:
    staticcheck ./...

vuln:
    govulncheck ./...

test:
    go test -v ./...

test-race:
    go test -race ./...

check: fmt-check vet lint test

build:
    #!/usr/bin/env zsh
    set -euo pipefail
    sha="$(git rev-parse --short HEAD 2>/dev/null || true)"
    if [[ -n "$sha" ]]; then
        branch="$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo detached)"
        [[ "$branch" == "HEAD" ]] && branch="detached"
        dirty=""
        [[ -n "$(git status --porcelain 2>/dev/null || true)" ]] && dirty="-dirty"
        git_info="${branch}@${sha}${dirty}"
    else
        git_info="unknown"
    fi
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.gitInfo=${git_info}" -o bin/rewit ./cmd/rewit

install: build
    mkdir -p ~/.local/bin
    cp bin/rewit ~/.local/bin/rewit

clean:
    rm -rf bin
