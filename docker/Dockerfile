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
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/management ./cmd/management
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/trusted-stage ./cmd/trusted-stage

FROM public.ecr.aws/lambda/provided:al2023 AS management
COPY --from=build --chmod=0555 /out/management /var/runtime/bootstrap
CMD ["bootstrap"]

FROM public.ecr.aws/lambda/provided:al2023 AS webhook
COPY --from=build --chmod=0555 /out/bootstrap /var/runtime/bootstrap
CMD ["bootstrap"]

FROM public.ecr.aws/lambda/provided:al2023 AS review-status
COPY --from=build --chmod=0555 /out/review-status /var/runtime/bootstrap
CMD ["bootstrap"]

FROM --platform=linux/amd64 debian:trixie-slim AS runtime-deps
ENV DEBIAN_FRONTEND=noninteractive TZ=UTC
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git python3 \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 65532 review \
 && useradd --uid 65532 --gid 65532 --home-dir /runtime/home --shell /usr/sbin/nologin review \
 && install -d -m 0755 /opt/providers /runtime /checkout /input /output /work /opt/mar \
 && install -d -m 0711 /var/lib/mar \
 && install -d -m 1777 /tmp
ADD --checksum=sha256:7fd643334cdc890b9a3c9384c3c7a8a5c4fef2d45b6853c849c4f7da5bcad044 \
    --chmod=0555 \
    https://github.com/conn-castle/agent-layer/releases/download/v1.0.0/al-linux-amd64 \
    /usr/local/bin/al
RUN install -m 0444 /dev/null /opt/mar/native-container
WORKDIR /checkout
ENTRYPOINT ["/usr/local/bin/reviewer"]

FROM runtime-deps AS runtime-base
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS trusted
COPY --from=build --chmod=0555 /out/trusted-stage /opt/mar/trusted-stage
ADD --checksum=sha256:fe45bbebf92ad3e27a583bbb2ddd1553c521ed4d49af5514dc0a40372ea5395c \
    --chmod=0444 \
    https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem \
    /etc/ssl/certs/rds-ca-bundle.pem
ADD --checksum=sha256:fdd768eb70f6409f80fcfa9f3a1c0adf0fc98d827ab3ce0bed2ac22762c5d786 \
    https://github.com/cli/cli/releases/download/v2.103.0/gh_2.103.0_linux_amd64.tar.gz \
    /tmp/gh.tgz
RUN set -eux; \
    tar -xzf /tmp/gh.tgz -C /tmp; \
    install -m 0555 /tmp/gh_2.103.0_linux_amd64/bin/gh /usr/local/bin/gh; \
    rm -rf /tmp/gh.tgz /tmp/gh_2.103.0_linux_amd64
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS codex
ENV MAR_NATIVE_VERSION=codex-0.163.0
ENV PATH=/opt/providers/codex:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    CODEX_DISABLE_AUTO_UPDATE=1
ADD --checksum=sha256:30efc97738b975940d78b59a9bea115fa34040b732807d54ec35ae6b7528de94 \
    https://registry.npmjs.org/@openai/codex/-/codex-0.163.0-linux-x64.tgz \
    /tmp/codex.tgz
RUN set -eux; \
    mkdir -p /tmp/codex; \
    tar -xzf /tmp/codex.tgz -C /tmp/codex; \
    vendor="$(find /tmp/codex -type d -name x86_64-unknown-linux-musl | head -n 1)"; \
    test -n "$vendor"; \
    install -d -m 0755 /opt/providers/codex/vendor; \
    cp -a "$vendor"/. /opt/providers/codex/vendor/; \
    ln -s vendor/bin/codex /opt/providers/codex/codex; \
    test -x /opt/providers/codex/vendor/bin/codex; \
    rm -rf /tmp/codex /tmp/codex.tgz; \
    chmod -R a-w /opt/providers/codex
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS claude
ENV MAR_NATIVE_VERSION=claude-2.1.308
ENV PATH=/opt/providers/claude:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    DISABLE_AUTOUPDATER=1
ADD --checksum=sha256:356733f185fa988e6bf3aa9a555269fdd167982a2e2a80d3c8a78037bb92ad58 \
    --chmod=0555 \
    https://downloads.claude.ai/claude-code-releases/2.1.308/linux-x64/claude \
    /opt/providers/claude/claude
RUN chmod a-w /opt/providers/claude
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS antigravity
ENV MAR_NATIVE_VERSION=antigravity-1.4.5-4952523841339392
ENV PATH=/opt/providers/antigravity:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    AGY_CLI_DISABLE_AUTO_UPDATE=true
ADD --checksum=sha256:90cc1894b6862510869ad4cf1a6f4c043b7ae7c095bad8d5c355788a0ca935c7 \
    https://storage.googleapis.com/antigravity-public/antigravity-cli/1.4.5-4952523841339392/linux-x64/cli_linux_x64.tar.gz \
    /tmp/agy.tgz
RUN set -eux; \
    mkdir -p /tmp/agy; \
    tar -xzf /tmp/agy.tgz -C /tmp/agy; \
    install -d -m 0755 /opt/providers/antigravity; \
    install -m 0555 /tmp/agy/antigravity /opt/providers/antigravity/agy; \
    rm -rf /tmp/agy /tmp/agy.tgz; \
    chmod -R a-w /opt/providers/antigravity
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS grok
# Python 3 is supplied by runtime-deps for native skills and stage tools.
ENV MAR_NATIVE_VERSION=grok-1.0.67
ENV PATH=/opt/providers/grok:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GROK_DISABLE_AUTOUPDATER=true \
    GROK_DISABLE_API_KEY_AUTH=true
ADD --checksum=sha256:ce33b1a29e37901f56fe59916cda7a1149e6fd377118f918e90d89f9abb52a51 \
    --chmod=0555 \
    https://x.ai/cli/grok-1.0.67-linux-x86_64 \
    /opt/providers/grok/grok
RUN chmod a-w /opt/providers/grok
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS muse
ENV MAR_NATIVE_VERSION=muse-1.4.12-R6909.1
ENV PATH=/opt/providers/muse:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    TBH_CREDENTIAL_BACKEND=file \
    TBH_DISABLE_TELEMETRY=1
# Install the raw binary: the shell launcher auto-updates and is not bundled.
ADD --checksum=sha256:81e8bb16289203ba8e0ca7f80c4b82e59ba35f5ee50aafef93a2a4116f2cb27f \
    --chmod=0555 \
    https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.4.12-R6909.1&file=muse-x86-linux \
    /opt/providers/muse/muse
RUN chmod a-w /opt/providers/muse
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer
