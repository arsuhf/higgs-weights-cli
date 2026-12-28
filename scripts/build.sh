#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
version=${1:?Usage: scripts/build.sh vX.Y.Z}
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || exit 2
go mod verify
mkdir -p dist
for os in darwin linux; do
  for arch in arm64 amd64; do
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -mod=readonly -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.version=$version" -o "dist/higgs-$os-$arch" .
  done
done
printf '%s\n' "$version" > dist/version
