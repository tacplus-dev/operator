#!/usr/bin/env bash
# Builds the release image (.github/workflows/release.yml) from SRC's Dockerfile.multiarch, one image for
# every architecture, labelled with VERSION and REVISION, and publishes it as $IMAGE:<TAG> for each TAG.
#
# Usage:  scripts/release-image.sh VERSION REVISION SRC BINS [TAG...]
#
# BINS holds schematic-operator-linux-<arch> for each architecture (scripts/release-build.sh), which the
# Dockerfile copies from its context. Without TAGs nothing is pushed: the dry run. ARCHS (default "arm64")
# are the architectures.
set -euo pipefail

version="$1"
revision="$2"
src="$(cd "$3" && pwd)"
bins="$(cd "$4" && pwd)"
shift 4
image="${IMAGE:-ghcr.io/tacplus-dev/operator}"
ctx="$(mktemp -d)"
trap 'rm -rf "$ctx"' EXIT

platforms=""
for arch in ${ARCHS:-arm64}; do
  case "$arch" in
    amd64|arm64) ;;
    *) echo "release-image.sh: unsupported architecture $arch" >&2; exit 1 ;;
  esac
  cp "$bins/schematic-operator-linux-$arch" "$ctx/"
  platforms+="${platforms:+,}linux/$arch"
done
cp "$src/Dockerfile.multiarch" "$ctx/Dockerfile"

args=(--platform "$platforms"
  --label "org.opencontainers.image.source=https://github.com/tacplus-dev/operator"
  --label "org.opencontainers.image.version=$version"
  --label "org.opencontainers.image.revision=$revision")
if (($#)); then
  for tag in "$@"; do args+=(-t "$image:$tag"); done
  args+=(--push)
else
  args+=(--output type=cacheonly)
fi
docker buildx build "${args[@]}" "$ctx"
