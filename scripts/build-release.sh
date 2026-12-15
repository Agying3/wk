#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (c) 2026 gao-gao-zai and contributors.
# Run on this project's selected build host after loading its environment.
# Docker packages these already-built artifacts; it does not compile the app.
set -euo pipefail
cd "$(dirname "$0")/.."
out="${1:?usage: bash scripts/build-release.sh /absolute/artifact/directory}"
mkdir -p "$out"
out="$(cd "$out" && pwd)"
export GOMAXPROCS="${GOMAXPROCS:-4}"
build_parallelism="${GO_BUILD_PARALLELISM:-1}"
[[ "$build_parallelism" =~ ^[1-9][0-9]*$ ]] || { echo 'GO_BUILD_PARALLELISM must be positive' >&2; exit 2; }
stage="$(mktemp -d "${TMPDIR:-/tmp}/workbuddy2api-release.XXXXXX")"
trap 'rm -rf -- "$stage"' EXIT
(
  cd react
  npm ci --ignore-scripts --no-audit --no-fund
  npm rebuild esbuild --ignore-scripts=false
  npm run build -- --outDir "$stage/frontend" --emptyOutDir
)
# The previous shell can cross the final management switch before requesting
# its hashed JS/CSS. Preserve those bytes before packaging either source or app.
python3 scripts/merge-frontend-assets.py --previous frontend --built "$stage/frontend"
mkdir -p frontend
cp -R "$stage/frontend/." frontend/
# Rebuilding an unpacked source release already has the vendored sources.
if [[ -f vendor/modules.txt ]]; then
  vendor_dir="$PWD/vendor"
else
  go mod vendor -o "$stage/vendor"
  vendor_dir="$stage/vendor"
fi
manifest_args=()
if [[ -n "${SOURCE_FILES_MANIFEST:-}" ]]; then
  manifest_args=(--manifest "$SOURCE_FILES_MANIFEST")
fi
python3 scripts/package-source.py --root "$PWD" --vendor-dir "$vendor_dir" \
  --output "$out/source.tar.gz" "${manifest_args[@]}"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -p="$build_parallelism" -trimpath -o "$out/wb2api" ./cmd/server
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -p="$build_parallelism" -trimpath -o "$out/login" ./cmd/login
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -p="$build_parallelism" -trimpath -o "$out/handoff-gateway" ./cmd/handoff-gateway
cp LICENSE NOTICE "$out/"
cp -R LICENSES "$out/"
cp Dockerfile Dockerfile.local Dockerfile.gateway "$out/"
cp -R frontend "$out/"
chmod 755 "$out" "$out/wb2api" "$out/login" "$out/handoff-gateway"
chmod 644 "$out/source.tar.gz" "$out/LICENSE" "$out/NOTICE" "$out/Dockerfile" "$out/Dockerfile.local" "$out/Dockerfile.gateway"
find "$out/frontend" "$out/LICENSES" -type d -exec chmod 755 {} +
find "$out/frontend" "$out/LICENSES" -type f -exec chmod 644 {} +
(cd "$out" && sha256sum wb2api login handoff-gateway source.tar.gz > SHA256SUMS)
chmod 644 "$out/SHA256SUMS"
