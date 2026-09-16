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
 && install -d -m 0755 /opt/providers /runtime /checkout /context /input /output /work /opt/mar \
 && install -d -m 0711 /var/lib/mar \
 && install -d -m 1777 /tmp
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer
ADD --checksum=sha256:ddd3f0a6d7845b19ed380be3aec2f7279a00fdc0b50918fc92c6adf4398ba027 \
    --chmod=0555 \
    https://github.com/conn-castle/agent-layer/releases/download/v0.20.0/al-linux-amd64 \
    /usr/local/bin/al
COPY schemas /opt/mar/schemas
WORKDIR /checkout
ENTRYPOINT ["/usr/local/bin/reviewer"]

FROM runtime-base AS trusted
ADD --checksum=sha256:e5bb2084ccf45087bda1c9bffdea0eb15ee67f0b91646106e466714f9de3c7e3 \
    --chmod=0444 \
    https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem \
    /etc/ssl/certs/rds-ca-bundle.pem
ADD --checksum=sha256:afada88676dfccea384e6cc28ae990b3e31bbc55f9d75c4697f902c757fa462b \
    https://github.com/cli/cli/releases/download/v2.82.1/gh_2.82.1_linux_amd64.tar.gz \
    /tmp/gh.tgz
RUN set -eux; \
    tar -xzf /tmp/gh.tgz -C /tmp; \
    install -m 0555 /tmp/gh_2.82.1_linux_amd64/bin/gh /usr/local/bin/gh; \
    rm -rf /tmp/gh.tgz /tmp/gh_2.82.1_linux_amd64

FROM runtime-base AS codex
ENV MAR_NATIVE_VERSION=codex-0.153.0
ENV PATH=/opt/providers/codex:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    CODEX_DISABLE_AUTO_UPDATE=1
ADD --checksum=sha256:856f408ea61b44a381b7d6fb7c82365dfcef649ae2a340fc01282cf63c30cd8a \
    https://registry.npmjs.org/@openai/codex/-/codex-0.153.0-linux-x64.tgz \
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
ENV MAR_NATIVE_VERSION=claude-2.1.259
ENV PATH=/opt/providers/claude:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    DISABLE_AUTOUPDATER=1
ADD --checksum=sha256:f7dd62ae415378018cd21dd950eb3bac174ab085830304d3b8b098146bfd47b6 \
    --chmod=0555 \
    https://downloads.claude.ai/claude-code-releases/2.1.259/linux-x64/claude \
    /opt/providers/claude/claude
RUN chmod -R a-w /opt/providers/claude

FROM runtime-base AS antigravity
ENV MAR_NATIVE_VERSION=antigravity-1.1.25-6680093607723008
ENV PATH=/opt/providers/antigravity:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    AGY_CLI_DISABLE_AUTO_UPDATE=true
ADD --checksum=sha256:45ab4a99884de17af76565a4ff8d9762d6e960067bd008fde9b050ec8fc9e421 \
    https://storage.googleapis.com/antigravity-public/antigravity-cli/1.1.25-6680093607723008/linux-x64/cli_linux_x64.tar.gz \
    /tmp/agy.tgz
RUN set -eux; \
    mkdir -p /tmp/agy; \
    tar -xzf /tmp/agy.tgz -C /tmp/agy; \
    install -d -m 0755 /opt/providers/antigravity; \
    install -m 0555 /tmp/agy/antigravity /opt/providers/antigravity/agy; \
    rm -rf /tmp/agy /tmp/agy.tgz; \
    chmod -R a-w /opt/providers/antigravity

FROM runtime-base AS grok
ENV MAR_NATIVE_VERSION=grok-1.0.5
ENV PATH=/opt/providers/grok:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GROK_DISABLE_AUTOUPDATER=true \
    GROK_DISABLE_API_KEY_AUTH=true
ADD --checksum=sha256:9ba87444e1819e8f6104adbbf4676a870c204380aa5c3e1c38a926c4ea677238 \
    --chmod=0555 \
    https://x.ai/cli/grok-1.0.5-linux-x86_64 \
    /opt/providers/grok/grok
RUN chmod -R a-w /opt/providers/grok
