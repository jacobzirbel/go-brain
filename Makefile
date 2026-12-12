# mattn/go-sqlite3 only builds FTS5 (full-text search) behind this tag; every
# build and test needs it, or the store fails with "no such module: fts5".
BUILD_TAGS = sqlite_fts5
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS    = -s -w -X main.version=$(VERSION)

.PHONY: build test vet run docker

build:
	CGO_ENABLED=1 go build -tags "$(BUILD_TAGS)" -trimpath -ldflags "$(LDFLAGS)" -o go-brain .

test:
	CGO_ENABLED=1 go test -tags "$(BUILD_TAGS)" -count=1 ./...

vet:
	go vet -tags "$(BUILD_TAGS)" ./...

run: build
	./go-brain

docker:
	docker build --build-arg VERSION=$(VERSION) -t go-brain:$(VERSION) .
