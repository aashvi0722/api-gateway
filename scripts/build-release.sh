#!/usr/bin/env bash
# Builds the programs for a release into dist/, and writes release-notes.md.
# Usage: bash scripts/build-release.sh v1.0.0
set -euo pipefail

version=${1#v}

# The notes are this version's section of the changelog.
awk -v heading="## $version" '$0 == heading {found = 1; next} /^## / {found = 0} found' \
  CHANGELOG.md > release-notes.md
if ! grep -q '[^[:space:]]' release-notes.md; then
  echo "CHANGELOG.md has no section for $version" >&2
  exit 1
fi

rm -rf dist
mkdir dist
for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
  os=${platform%/*} arch=${platform#*/}
  folder=api-gateway_${version}_${os}_${arch}
  mkdir "dist/$folder"
  extension=""
  if [ "$os" = windows ]; then extension=.exe; fi
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags="-s -w -X main.version=$version" -o "dist/$folder/gateway$extension" ./cmd/gateway
  cp -r LICENSE THIRD_PARTY_LICENSES README.md configs "dist/$folder/"
  if [ "$os" = windows ]; then
    (cd dist && zip -qr "$folder.zip" "$folder")
  else
    tar -C dist -czf "dist/$folder.tar.gz" "$folder"
  fi
  rm -r "dist/$folder"
done
(cd dist && sha256sum -- * > checksums.txt)
