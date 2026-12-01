# Build context is the repo root (docker-compose.yml's `context: .`) —
# cmd/watcher shares go.mod with the rest of the module but runs as its own
# container next to cmd/server.
FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
# GODEBUG=http2client=0: see cmd/ratefetcher/Dockerfile.
RUN GODEBUG=http2client=0 go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/watcher ./cmd/watcher

# alpine, not scratch/distroless: db.Migrate needs migrations/ on disk at a
# relative path, and CA certs are needed for HTTPS calls to chain explorers.
FROM alpine:3.20
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=builder /out/watcher ./watcher
COPY migrations ./migrations
ENTRYPOINT ["./watcher"]
