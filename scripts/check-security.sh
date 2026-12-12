#!/bin/sh
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
cd "$root"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.27.5}"
export CGO_ENABLED=0
mkdir -p dist/tools dist/security
GOBIN="$root/dist/tools" go install golang.org/x/vuln/cmd/govulncheck@v1.9.0
for arch in ${MINIGO_ARCHES:-amd64 arm64}; do
    GOOS=linux GOARCH="$arch" dist/tools/govulncheck -tags=kqueue \
        ./cmd ./internal/... github.com/minio/console/api github.com/minio/mc \
        > "dist/security/govulncheck-$arch.txt"
    cat "dist/security/govulncheck-$arch.txt"
done
npm --prefix console/web-app audit --omit=dev --audit-level=low
node console/web-app/scripts/guard-picomatch.mjs --check
npm --prefix console/web-app audit --audit-level=low
