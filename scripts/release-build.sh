#!/usr/bin/env bash
# The gates and the binaries of a release (.github/workflows/release.yml), in the build image the release's
# tacplus.lock pins by digest: `just gates`, as every land's build runs them, with the image's own tacplus,
# then the static operator for each architecture, stamped with VERSION, to OUT/schematic-operator-linux-<arch>
# (the names Dockerfile.multiarch copies and `schematic-operator upgrade` downloads).
#
# Usage:  scripts/release-build.sh SRC VERSION OUT
#
# SRC is the release's source, a scratch worktree of its tag: its own justfile and tacplus.lock run its gates.
# The workflow's checkout is mounted too, since SRC's git is there. ARCHS (default "arm64") are the
# architectures to build. GH_TOKEN, when set, is passed to tacplus, which reads its releases through the
# GitHub API. Go's VCS stamping is off: the binary's commit is the image's revision label
# (scripts/release-image.sh), not a stamp.
set -euo pipefail

src="$(cd "$1" && pwd)"
version="$2"
mkdir -p "$3"
out="$(cd "$3" && pwd)"
root="$(cd "$(dirname "$0")/.." && pwd)"
lock="$src/tacplus.lock"
[[ -f "$lock" ]] || { echo "release-build.sh: $src has no tacplus.lock" >&2; exit 1; }
image="$(sed -n -E 's/^build_image:[[:space:]]*"?([^"[:space:]]+)"?.*$/\1/p' "$lock" | head -1)"
[[ "$image" == *@sha256:* ]] || { echo "release-build.sh: $lock names no build_image by digest" >&2; exit 1; }
echo "release-build.sh: $version, tacplus $(sed -n 's/^tacplus:[[:space:]]*//p' "$lock"), in $image"

docker run --rm -u "$(id -u):$(id -g)" -e HOME=/tmp -e GOFLAGS=-buildvcs=false -e TACPLUS_BIN=tacplus \
  -e GH_TOKEN -e ARCHS="${ARCHS:-arm64}" -e VERSION="$version" -e OUT="$out" \
  -v "$src:$src" -v "$root:$root" -v "$out:$out" -w "$src" \
  "$image" sh -euc '
    just gates
    for arch in $ARCHS; do
      CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -buildvcs=false \
        -ldflags="-s -w -buildid= -X github.com/tacplus-dev/operator/pkg/bootstrap.Version=$VERSION" \
        -o "$OUT/schematic-operator-linux-$arch" ./cmd/cavalier-operator
    done'
