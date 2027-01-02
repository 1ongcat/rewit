set shell := ["zsh", "-cu"]
export PATH := env("HOME") / "go/bin:" + env("PATH")

default:
    @just --list

fmt:
    gofmt -w cmd internal

fmt-check:
    test -z "$(gofmt -l cmd internal)"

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

build-trace:
    mkdir -p bin
    clang -dynamiclib -O2 -Wall -Wextra -fvisibility=hidden -o bin/librewit_trace.dylib sidecar/causetrace/rewit_trace.c

install: build build-trace
    mkdir -p ~/.local/bin ~/.local/libexec/rewit
    cp bin/rewit ~/.local/bin/rewit
    cp bin/librewit_trace.dylib ~/.local/libexec/rewit/librewit_trace.dylib

clean:
    rm -rf bin

# Fast changed-only pre-commit gate (Go + Shell + Spellcheck)
preflight:
    #!/usr/bin/env zsh
    set -euo pipefail
    changed=("${(@f)$(git diff --name-only --cached --diff-filter=ACMR; git diff --name-only --diff-filter=ACMR)}")
    changed=(${(u)changed:#})
    filtered=()
    for f in "${changed[@]}"; do
        case "$f" in
            .rewit/*|vendor/*|bin/*) continue ;;
        esac
        [ -f "$f" ] && filtered+=("$f")
    done
    (( ${#filtered[@]} == 0 )) && { echo "preflight: no changes"; exit 0; }

    go_files=(${(M)filtered:#*.go})
    if (( ${#go_files[@]} > 0 )); then
        unformatted="$(gofmt -l "${go_files[@]}")"
        if [ -n "$unformatted" ]; then
            echo "Unformatted Go files:" >&2
            printf '%s\n' "$unformatted" >&2
            exit 1
        fi
        go vet ./...
        staticcheck ./...
        go test ./...
    fi

    sh_files=(${(M)filtered:#(*.sh|.githooks/*)})
    if (( ${#sh_files[@]} > 0 )); then
        shfmt -d "${sh_files[@]}"
        shellcheck "${sh_files[@]}"
    fi

    typos "${filtered[@]}"
    echo "preflight: all checks passed"
