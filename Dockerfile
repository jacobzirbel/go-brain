# syntax=docker/dockerfile:1

# ── Build ───────────────────────────────────────────────────────────────────────
# go-sqlite3 is cgo, so this stage needs a C toolchain; the bookworm image has one.
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=1 go build -tags sqlite_fts5 -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" -o /out/go-brain . \
 && mkdir -p /out/data

# ── Run ─────────────────────────────────────────────────────────────────────────
# distroless/base carries glibc for the cgo binary and nothing else: no shell,
# no package manager, runs as an unprivileged user.
FROM gcr.io/distroless/base-debian12:nonroot
COPY --from=build /out/go-brain /usr/local/bin/go-brain
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV DB_PATH=/data/brain.db \
    PORT=3049
VOLUME /data
EXPOSE 3049
USER nonroot
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/usr/local/bin/go-brain", "-healthcheck"]
ENTRYPOINT ["/usr/local/bin/go-brain"]
