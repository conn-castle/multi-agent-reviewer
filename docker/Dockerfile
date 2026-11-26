# syntax=docker/dockerfile:1.7
# Provider-specific native review images and a trusted stage image.
# Final targets: trusted, codex, claude, antigravity, grok, muse.
# The trusted parent runs as root so it can hand off work to uid 65532.

FROM --platform=linux/amd64 golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o /out/reviewer ./cmd/reviewer
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/bootstrap ./cmd/webhook
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/review-status ./cmd/review-status
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/review-recorder ./cmd/review-recorder
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/review-retention ./cmd/review-retention
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/management ./cmd/management
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/trusted-stage ./cmd/trusted-stage

FROM public.ecr.aws/lambda/provided:al2023 AS management
COPY docs/redistribution /usr/share/doc/mar/third-party
COPY --from=build --chmod=0555 /out/management /var/runtime/bootstrap
CMD ["bootstrap"]

FROM public.ecr.aws/lambda/provided:al2023 AS webhook
COPY docs/redistribution /usr/share/doc/mar/third-party
COPY --from=build --chmod=0555 /out/bootstrap /var/runtime/bootstrap
CMD ["bootstrap"]

FROM public.ecr.aws/lambda/provided:al2023 AS review-status
COPY docs/redistribution /usr/share/doc/mar/third-party
COPY --from=build --chmod=0555 /out/review-status /var/runtime/bootstrap
COPY --from=build --chmod=0555 /out/review-recorder /var/runtime/review-recorder
COPY --from=build --chmod=0555 /out/review-retention /var/runtime/review-retention
CMD ["bootstrap"]

FROM --platform=linux/amd64 debian:trixie-slim AS runtime-deps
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
ADD --checksum=sha256:bfd7dcab9604cde5c2c2bb3b9ff527171cd3b589349bda2b0f50653ee0a491c5 \
    --chmod=0555 \
    https://github.com/conn-castle/agent-layer/releases/download/v1.4.0/al-linux-amd64 \
    /usr/local/bin/al
RUN install -m 0444 /dev/null /opt/mar/native-container
WORKDIR /checkout
ENTRYPOINT ["/usr/local/bin/reviewer"]

FROM runtime-deps AS runtime-base
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS trusted
COPY --from=build --chmod=0555 /out/trusted-stage /opt/mar/trusted-stage
ADD --checksum=sha256:90a6f1a7978a1b1b096dca6c57511ca48d3b8cf052f8e704baf358f34ea2f21b \
    --chmod=0444 \
    https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem \
    /etc/ssl/certs/rds-ca-bundle.pem
ADD --checksum=sha256:a476449fa9625413c54a3734eded62e9e480e49f421ff08e7f3b3879c059a033 \
    https://github.com/cli/cli/releases/download/v2.106.0/gh_2.106.0_linux_amd64.tar.gz \
    /tmp/gh.tgz
RUN set -eux; \
    tar -xzf /tmp/gh.tgz -C /tmp; \
    install -m 0555 /tmp/gh_2.106.0_linux_amd64/bin/gh /usr/local/bin/gh; \
    rm -rf /tmp/gh.tgz /tmp/gh_2.106.0_linux_amd64
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

# Native provider payloads are acquired in customer AWS by the pinned worker.

FROM runtime-base AS codex

FROM runtime-base AS claude

FROM runtime-base AS antigravity

FROM runtime-base AS grok

FROM runtime-base AS muse
