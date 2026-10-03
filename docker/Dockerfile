# syntax=docker/dockerfile:1.7
# Provider-specific native review images and a trusted stage image.
# Final targets: trusted, codex, claude, antigravity, grok, muse.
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
ADD --checksum=sha256:ed873d802df6a7e635838cb4d9ae62d3b15ec1461fed3b558deb19b4c8c6aeb1 \
    --chmod=0555 \
    https://github.com/conn-castle/agent-layer/releases/download/v0.23.1/al-linux-amd64 \
    /usr/local/bin/al
COPY schemas /opt/mar/schemas
WORKDIR /checkout
ENTRYPOINT ["/usr/local/bin/reviewer"]

FROM runtime-base AS trusted
ADD --checksum=sha256:e5bb2084ccf45087bda1c9bffdea0eb15ee67f0b91646106e466714f9de3c7e3 \
    --chmod=0444 \
    https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem \
    /etc/ssl/certs/rds-ca-bundle.pem
ADD --checksum=sha256:bb766f710eef8ede859c18578c72c327597cd4c8a85b06001b1f3843c6019386 \
    https://github.com/cli/cli/releases/download/v2.102.0/gh_2.102.0_linux_amd64.tar.gz \
    /tmp/gh.tgz
RUN set -eux; \
    tar -xzf /tmp/gh.tgz -C /tmp; \
    install -m 0555 /tmp/gh_2.102.0_linux_amd64/bin/gh /usr/local/bin/gh; \
    rm -rf /tmp/gh.tgz /tmp/gh_2.102.0_linux_amd64

FROM runtime-base AS codex
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 \
 && rm -rf /var/lib/apt/lists/*
ENV MAR_NATIVE_VERSION=codex-0.160.0
ENV PATH=/opt/providers/codex:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    CODEX_DISABLE_AUTO_UPDATE=1
ADD --checksum=sha256:37a41d61c3399182b8c727b77090cc7a1566bd849d0f09070a0bbc6fec4c58dc \
    https://registry.npmjs.org/@openai/codex/-/codex-0.160.0-linux-x64.tgz \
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
ENV MAR_NATIVE_VERSION=claude-2.1.288
ENV PATH=/opt/providers/claude:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    DISABLE_AUTOUPDATER=1
ADD --checksum=sha256:0298068b686e7fdbaf9402a7a587bb7f49c0b0e084de09f69145a0719207640c \
    --chmod=0555 \
    https://downloads.claude.ai/claude-code-releases/2.1.288/linux-x64/claude \
    /opt/providers/claude/claude
RUN chmod -R a-w /opt/providers/claude

FROM runtime-base AS antigravity
ENV MAR_NATIVE_VERSION=antigravity-1.2.15-5434575321694208
ENV PATH=/opt/providers/antigravity:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    AGY_CLI_DISABLE_AUTO_UPDATE=true
ADD --checksum=sha256:bbd4a4b29f0e9fe1fc2e1345b5d44fa08540e43014da46bc2c4bf70cf05745d8 \
    https://storage.googleapis.com/antigravity-public/antigravity-cli/1.2.15-5434575321694208/linux-x64/cli_linux_x64.tar.gz \
    /tmp/agy.tgz
RUN set -eux; \
    mkdir -p /tmp/agy; \
    tar -xzf /tmp/agy.tgz -C /tmp/agy; \
    install -d -m 0755 /opt/providers/antigravity; \
    install -m 0555 /tmp/agy/antigravity /opt/providers/antigravity/agy; \
    rm -rf /tmp/agy /tmp/agy.tgz; \
    chmod -R a-w /opt/providers/antigravity

FROM runtime-base AS grok
# Bundled native review skills use Python 3 for host setup and cleanup.
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 \
 && rm -rf /var/lib/apt/lists/*
ENV MAR_NATIVE_VERSION=grok-1.0.46
ENV PATH=/opt/providers/grok:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GROK_DISABLE_AUTOUPDATER=true \
    GROK_DISABLE_API_KEY_AUTH=true
ADD --checksum=sha256:41626a53292324140b92556b9d42ff5542e3dcd04aff85eafb8689dd4adb44fc \
    --chmod=0555 \
    https://x.ai/cli/grok-1.0.46-linux-x86_64 \
    /opt/providers/grok/grok
RUN chmod -R a-w /opt/providers/grok

FROM runtime-base AS muse
ENV MAR_NATIVE_VERSION=muse-1.4.2-R4684.1
ENV PATH=/opt/providers/muse:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    TBH_CREDENTIAL_BACKEND=file \
    TBH_DISABLE_TELEMETRY=1
# Install the raw binary: the shell launcher auto-updates and is not bundled.
ADD --checksum=sha256:dfb3096c91f4767c4d98006460800b7ba906a0b1a408280a926a8dc19a1af64f \
    --chmod=0555 \
    https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.4.2-R4684.1&file=muse-x86-linux \
    /opt/providers/muse/muse
RUN chmod -R a-w /opt/providers/muse
