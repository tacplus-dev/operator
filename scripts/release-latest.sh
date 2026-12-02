#!/usr/bin/env bash
# The flag `gh release create` takes for a release (.github/workflows/release.yml): --latest when it is the
# highest release by version, --latest=false otherwise, so a patch on an older line (or an older tag
# released late) is never marked Latest; --prerelease for a pre-release (vX.Y.Z-rc.N).
#
# Usage:  scripts/release-latest.sh vX.Y.Z[-pre]
#
# Run in the checkout with its tags fetched. Tested by scripts/release_test.sh.
set -euo pipefail

ref="$1"
if [[ "${ref#v}" =~ ^[0-9]+\.[0-9]+\.[0-9]+-[0-9A-Za-z.-]+$ ]]; then
  echo "--prerelease"
  exit 0
fi
if [[ ! "${ref#v}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "release-latest.sh: $ref is not vMAJOR.MINOR.PATCH" >&2
  exit 1
fi

highest="$(git tag -l 'v*' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -t. -k1.2,1n -k2,2n -k3,3n | tail -1)"
if [[ "$highest" == "$ref" ]]; then
  echo "--latest"
else
  echo "--latest=false"
fi
