# Local development builds only — not used in CI/CD.

TACPLUS := env_var_or_default("TACPLUS_BIN", "tacplus")

default: local-binary container

local-binary: generate validate-generated-output
    mkdir -p target
    go build -trimpath -ldflags="-s -w -X github.com/tacplus-dev/operator/pkg/bootstrap.Version=v1.2.0" -o target/schematic-operator ./cmd/cavalier-operator

container: generate validate-generated-output
    mkdir -p bin
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w -X github.com/tacplus-dev/operator/pkg/bootstrap.Version=v1.2.0" -o bin/operator-linux-arm64 ./cmd/cavalier-operator
    docker buildx build --platform linux/arm64 -t ghcr.io/tacplus-dev/operator:latest --load .
    rm -f bin/operator-linux-arm64

# Generated-output gate. Every artifact `schematic-operator generate` emits is a
# serialized proto its consumer validates at boot; this asserts the emitted
# bytes still satisfy those protos' spec.assert_* constraints, so a field that
# became assert_required upstream fails here instead of crash-looping a pod.
# Runs as part of `local-binary` and `container`, after `generate` has
# refreshed tacplus/ — the gate has to see the current generated code.
validate-generated-output:
  go test ./pkg/bootstrap/ -run 'TestGeneratedOutputSatisfiesConsumerProtos|TestGeneratedKernelConfigCarriesEveryRequiredField|TestValidateDeployConfigsNamesTheMissingField|TestEveryDeployArtifactIsClassified' -count=1

# The repository's gates: what CI's proto-validate and .build-binary enforce,
# plus gofmt and vet. `generate` runs first so every check sees freshly
# generated code; `go test ./...` includes the validate-generated-output tests.
gates: generate
  # tacplus-dev works without its upstream (#8): no reference to it outside the provenance
  # and the dated records (the brackets keep this line from matching itself).
  upstream="$(git grep -n -I -i -E 'sea[b]eam|sona[r]|scott[y]' -- . ':!PROVENANCE.md' ':!decisions' ':!ROADMAP.md' ':!HISTORY.md' ':!STATE.md' ':!PROPOSALS.md' ':!QUESTIONS.md' || true)"; test -z "$upstream" || { echo "upstream references:" >&2; echo "$upstream" >&2; exit 1; }
  # The release images run as the fixed non-root UID/GID of their distroless nonroot base, said explicitly (#26).
  for f in Dockerfile Dockerfile.multiarch; do user="$(grep -E '^USER ' "$f" | tail -n1 | awk '{print $2}' || true)"; test "$user" = "65532:65532" || { echo "$f: the last USER must be 65532:65532, not '${user:-root}'" >&2; exit 1; }; done
  test -z "$(gofmt -l $(git ls-files '*.go'))"
  go vet ./...
  go build ./...
  go test ./... -count=1
  # The release image copies the binary the gates built for its platform (looper#287: one buildx build for
  # linux/amd64 and linux/arm64 from what the gates built): the Dockerfile copies bin/operator-linux-${TARGETARCH}
  # and no other binary from beside it, and the gates build both.
  grep -qxF 'COPY bin/operator-linux-${TARGETARCH} /schematic-operator' Dockerfile || { echo "Dockerfile: the image must copy the gates' binary for its platform, bin/operator-linux-\${TARGETARCH}" >&2; exit 1; }
  if grep -E '^(COPY|ADD) ' Dockerfile | grep -vF -e '--from=' | grep -vF -e '${TARGETARCH}'; then echo "Dockerfile: copies a file from beside it that is not per platform" >&2; exit 1; fi
  # .dockerignore excludes everything but what the Dockerfile copies: the per-platform binaries must reach the context
  # (the main release's publish of 5369ecb failed with them excluded, 2026-12-08).
  grep -qxF '!bin/operator-linux-*' .dockerignore || { echo ".dockerignore: must let bin/operator-linux-* into the build context ('!bin/operator-linux-*')" >&2; exit 1; }
  for arch in amd64 arm64; do CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags="-s -w" -o "bin/operator-linux-$arch" ./cmd/cavalier-operator; done

generate:
  #!/usr/bin/env bash
  set -euo pipefail
  # tacplus.yaml (its floor, depends, states: all) says what to generate from;
  # the other services' contracts come through depends, not local proto trees.
  {{TACPLUS}} build --tag latest
  # pkg/bootstrap embeds the registry so the binary is self-contained; tacplus/ is
  # gitignored and absent in-cluster, and Go embed cannot reach a parent dir.
  cp tacplus/registry.json pkg/bootstrap/registry.json
  go mod tidy

# The fresh-install binary the protected SeaTrials install job runs (#98), from a clean checkout of the merged
# commit in the build image tacplus.lock pins, for the cluster's arm64 nodes, where that job runs. Reproducible given the same generated registry: `generate`
# resolves it at build time, so its sha256 is printed with the binary's. The build refuses a Go other than the
# one go.mod names and a generate that changed go.mod or go.sum.
fresh-install: generate
  git diff --exit-code go.mod go.sum
  test "$(GOTOOLCHAIN=local go env GOVERSION)" = "go$(awk '$1 == "go" {print $2}' go.mod)"
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 GOFLAGS=-mod=readonly GOTOOLCHAIN=local go build -trimpath -buildvcs=false -ldflags="-s -w" -o bin/fresh-install-linux-arm64 ./cmd/fresh-install
  sha256sum bin/fresh-install-linux-arm64 pkg/bootstrap/registry.json
