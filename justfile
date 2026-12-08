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

# Bundle a config directory's services/ tree into the base64 tar.gz that this
# chart's `config.bundle` value expects:
#
#   just pack ../../bootstrap-local/bootstrap
#   helm upgrade ... --set-string config.bundle="$(cat config-bundle.tar.gz.b64)"
#
# The three tar flags are load-bearing on macOS, not tidiness. The rego sources
# carry a com.apple.provenance xattr, and a plain `tar czf` stores each one as
# an AppleDouble `._name` member. Those extract as REAL files under the Linux
# tar in the chart's extract-config initContainer, and opa's collectRegoFiles
# filters on the .rego suffix alone — so it hands `._main.rego` to
# rego.PrepareForEval and opa0 crash-loops on `rego_parse_error: illegal null
# character`. That is how the 2026-09-04 opa0 outage happened: this recipe did
# not exist and the bundle was packed by hand.

# Bundle a config dir's services/ tree into the chart's config.bundle value.
pack config_dir out="config-bundle.tar.gz.b64":
  #!/usr/bin/env bash
  set -euo pipefail
  if [[ ! -d "{{config_dir}}/services" ]]; then
      echo "No services/ under {{config_dir}}" >&2
      exit 1
  fi
  COPYFILE_DISABLE=1 tar --no-xattrs --format=ustar -czf - \
      --exclude='._*' \
      --exclude='.DS_Store' \
      -C "{{config_dir}}" services | base64 > "{{out}}"
  echo "Bundle: {{out}} ($(wc -c < "{{out}}" | tr -d ' ') bytes)"
