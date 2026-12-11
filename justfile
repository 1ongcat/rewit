set shell := ["zsh", "-cu"]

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

test:
    go test -v ./...

check: fmt-check vet lint test

build:
    go build -trimpath -ldflags="-s -w" -o bin/rewit ./cmd/rewit
