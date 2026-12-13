#!/bin/bash
set -e

# Builds the static ARM64 injector into ./thirdeye-injector-arm64 (repo root).
# The repo root is mounted (not just injector/) so the output lands on the host.
cd "$(dirname "$0")"

docker run --rm \
  -v "$PWD":/src \
  -w /src/injector \
  -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=arm64 \
  golang:1.23-alpine \
  sh -c "apk add --no-cache git >/dev/null && go build -buildvcs=false -trimpath -o /src/thirdeye-injector-arm64 -ldflags='-s -w' . && chown $(id -u):$(id -g) /src/thirdeye-injector-arm64"

echo "✓ Built thirdeye-injector-arm64"
