# syntax=docker/dockerfile:1.7
# Provider-specific native review images and a trusted stage image.
# Final targets: trusted, codex, claude, antigravity, grok.
# The trusted parent runs as root so it can hand off work to uid 65532.

FROM --platform=linux/amd64 golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o /out/reviewer ./cmd/reviewer
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/bootstrap ./cmd/webhook
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/review-status ./cmd/review-status
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags lambda.norpc -ldflags='-s -w' -o /out/management ./cmd/management

FROM public.ecr.aws/lambda/provided:al2023 AS management
COPY --from=build --chmod=0555 /out/management /var/runtime/bootstrap
CMD ["bootstrap"]

FROM public.ecr.aws/lambda/provided:al2023 AS webhook
COPY --from=build --chmod=0555 /out/bootstrap /var/runtime/bootstrap
CMD ["bootstrap"]

FROM public.ecr.aws/lambda/provided:al2023 AS review-status
COPY --from=build --chmod=0555 /out/review-status /var/runtime/bootstrap
CMD ["bootstrap"]

FROM --platform=linux/amd64 debian:trixie-slim AS runtime-base
ENV DEBIAN_FRONTEND=noninteractive TZ=UTC
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 65532 review \
 && useradd --uid 65532 --gid 65532 --home-dir /runtime/home --shell /usr/sbin/nologin review \
 && install -d -m 0755 /opt/providers /runtime /checkout /input /output /work /opt/mar \
 && install -d -m 0711 /var/lib/mar \
 && install -d -m 1777 /tmp
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer
ADD --checksum=sha256:ea16cc701e4ce62eb079e1d0520a56eb05f1d406fa6a72adda1998f79ff656e0 \
    --chmod=0555 \
    https://github.com/conn-castle/agent-layer/releases/download/v0.22.0/al-linux-amd64 \
    /usr/local/bin/al
COPY schemas /opt/mar/schemas
WORKDIR /checkout
ENTRYPOINT ["/usr/local/bin/reviewer"]

FROM runtime-base AS trusted
ADD --checksum=sha256:e5bb2084ccf45087bda1c9bffdea0eb15ee67f0b91646106e466714f9de3c7e3 \
    --chmod=0444 \
    https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem \
    /etc/ssl/certs/rds-ca-bundle.pem
ADD --checksum=sha256:9bca2d1c16825f109907a23307628a2f0698fbf99662b73a5cf0b020293072b8 \
    https://github.com/cli/cli/releases/download/v2.101.0/gh_2.101.0_linux_amd64.tar.gz \
    /tmp/gh.tgz
RUN set -eux; \
    tar -xzf /tmp/gh.tgz -C /tmp; \
    install -m 0555 /tmp/gh_2.101.0_linux_amd64/bin/gh /usr/local/bin/gh; \
    rm -rf /tmp/gh.tgz /tmp/gh_2.101.0_linux_amd64

FROM runtime-base AS codex
ENV MAR_NATIVE_VERSION=codex-0.155.1
ENV PATH=/opt/providers/codex:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    CODEX_DISABLE_AUTO_UPDATE=1
ADD --checksum=sha256:f110cccdd50b0be8130b84f45b3144ea775c233f1c8bd8226da6ee719d63d206 \
    https://registry.npmjs.org/@openai/codex/-/codex-0.155.1-linux-x64.tgz \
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

FROM runtime-base AS claude
ENV MAR_NATIVE_VERSION=claude-2.1.278
ENV PATH=/opt/providers/claude:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    DISABLE_AUTOUPDATER=1
ADD --checksum=sha256:5c4735937844e84f8a93306e841a5b0e12252909b07870f789b190468da147ab \
    --chmod=0555 \
    https://downloads.claude.ai/claude-code-releases/2.1.278/linux-x64/claude \
    /opt/providers/claude/claude
RUN chmod -R a-w /opt/providers/claude

FROM runtime-base AS antigravity
ENV MAR_NATIVE_VERSION=antigravity-1.2.7-6731160148115456
ENV PATH=/opt/providers/antigravity:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    AGY_CLI_DISABLE_AUTO_UPDATE=true
ADD --checksum=sha256:e410dd56d8c213ef12643d3ff5eaaab57a17e05bbf72e9415322f23879fc4a18 \
    https://storage.googleapis.com/antigravity-public/antigravity-cli/1.2.7-6731160148115456/linux-x64/cli_linux_x64.tar.gz \
    /tmp/agy.tgz
RUN set -eux; \
    mkdir -p /tmp/agy; \
    tar -xzf /tmp/agy.tgz -C /tmp/agy; \
    install -d -m 0755 /opt/providers/antigravity; \
    install -m 0555 /tmp/agy/antigravity /opt/providers/antigravity/agy; \
    rm -rf /tmp/agy /tmp/agy.tgz; \
    chmod -R a-w /opt/providers/antigravity

FROM runtime-base AS grok
ENV MAR_NATIVE_VERSION=grok-1.0.40
ENV PATH=/opt/providers/grok:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GROK_DISABLE_AUTOUPDATER=true \
    GROK_DISABLE_API_KEY_AUTH=true
ADD --checksum=sha256:92c997dfd109c0672d40d5ae6fbd15835d53ffaf12cf9ea124d22aaef3ff23fc \
    --chmod=0555 \
    https://x.ai/cli/grok-1.0.40-linux-x86_64 \
    /opt/providers/grok/grok
RUN chmod -R a-w /opt/providers/grok
