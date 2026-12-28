# syntax=docker/dockerfile:1.7
# Provider-specific native review images and a trusted stage image.
# Final targets: runtime-base (shared by codex/claude/antigravity/grok/muse), trusted.
# The Lambda functions are ZIP packages (cmd/package-lambdas), not images.
# The trusted parent runs as root so it can hand off work to uid 65532.

FROM --platform=linux/amd64 golang:1.26-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o /out/reviewer ./cmd/reviewer

FROM --platform=linux/amd64 debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS runtime-deps
COPY docs/redistribution /usr/share/doc/mar/third-party
ENV DEBIAN_FRONTEND=noninteractive TZ=UTC
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git python3 \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 65532 review \
 && useradd --uid 65532 --gid 65532 --home-dir /runtime/home --shell /usr/sbin/nologin review \
 && install -d -m 0755 /opt/providers /runtime /checkout /input /output /work /opt/mar \
 && install -d -m 0711 /var/lib/mar \
 && install -d -m 1777 /tmp
ADD --checksum=sha256:542e4452ce646cdd718f835ff05f551d3a74d0030d0df1368bbaabc81d83bb01 \
    --chmod=0555 \
    https://github.com/conn-castle/agent-layer/releases/download/v1.14.2/al-linux-amd64 \
    /usr/local/bin/al
RUN install -m 0444 /dev/null /opt/mar/native-container
WORKDIR /checkout
ENTRYPOINT ["/usr/local/bin/reviewer"]

FROM runtime-deps AS runtime-base
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM scratch AS gh-archive
ADD --checksum=sha256:09e70fd99387e52be0194131aafbac111d3404970ccc0a936f77654bba5f691e \
    https://github.com/cli/cli/releases/download/v2.108.0/gh_2.108.0_linux_amd64.tar.gz \
    /gh.tgz

FROM runtime-deps AS trusted
ADD --checksum=sha256:90a6f1a7978a1b1b096dca6c57511ca48d3b8cf052f8e704baf358f34ea2f21b \
    --chmod=0444 \
    https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem \
    /etc/ssl/certs/rds-ca-bundle.pem
RUN --mount=type=bind,from=gh-archive,source=/gh.tgz,target=/tmp/gh.tgz,readonly \
    set -eux; \
    tar -xzf /tmp/gh.tgz -C /tmp; \
    install -m 0555 /tmp/gh_2.108.0_linux_amd64/bin/gh /usr/local/bin/gh; \
    rm -rf /tmp/gh_2.108.0_linux_amd64
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

# Native provider payloads are acquired in customer AWS by the pinned worker.
