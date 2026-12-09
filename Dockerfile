# syntax=docker/dockerfile:1

FROM docker.io/library/golang:1.27-bookworm AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Static binary with embedded PWA assets — zero CGo, tiny footprint for distroless
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w" \
    -o /out/vaultdrive \
    ./cmd/vaultdrive && \
    mkdir -p /out/data

# Distroless static runtime (nonroot user UID 65532, includes CA certs for Google Drive & MEGA TLS)
FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app
COPY --from=builder /out/vaultdrive /app/vaultdrive
COPY --from=builder --chown=65532:65532 /out/data /data

ENV PORT=8080
ENV DATA_DIR=/data

VOLUME ["/data"]
EXPOSE 8080

USER nonroot
ENTRYPOINT ["/app/vaultdrive"]
