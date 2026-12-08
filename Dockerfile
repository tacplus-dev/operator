FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
# This platform's binary, as the gates built it: the release builds linux/amd64
# and linux/arm64 in one buildx build from what the gates built (looper#287), so
# `just gates` builds bin/operator-linux-<arch> for both and the image copies its
# platform's by TARGETARCH; a fleet's image build places its binary there too.
ARG TARGETARCH
COPY bin/operator-linux-${TARGETARCH} /schematic-operator
# The base's nonroot user, said here so the image stays non-root whatever the
# base (#26). The operator writes nothing in the image: /config is mounted.
USER 65532:65532
ENTRYPOINT ["/schematic-operator"]
