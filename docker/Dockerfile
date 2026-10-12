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
 && apt-get install -y --no-install-recommends ca-certificates git \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 65532 review \
 && useradd --uid 65532 --gid 65532 --home-dir /runtime/home --shell /usr/sbin/nologin review \
 && install -d -m 0755 /opt/providers /runtime /checkout /input /output /work /opt/mar \
 && install -d -m 0711 /var/lib/mar \
 && install -d -m 1777 /tmp
ADD --checksum=sha256:17d5edf3b7377f5927cb2fcaf962c412065824db167b6a4ed1d9afadb69ff8be \
    --chmod=0555 \
    https://github.com/conn-castle/agent-layer/releases/download/v0.24.3/al-linux-amd64 \
    /usr/local/bin/al
RUN install -m 0444 /dev/null /opt/mar/native-container
COPY schemas /opt/mar/schemas
WORKDIR /checkout
ENTRYPOINT ["/usr/local/bin/reviewer"]

FROM runtime-deps AS runtime-base
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS trusted
COPY --from=build --chmod=0555 /out/trusted-stage /opt/mar/trusted-stage
ADD --checksum=sha256:fe45bbebf92ad3e27a583bbb2ddd1553c521ed4d49af5514dc0a40372ea5395c \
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
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS codex
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 \
 && rm -rf /var/lib/apt/lists/*
ENV MAR_NATIVE_VERSION=codex-0.162.1
ENV PATH=/opt/providers/codex:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    CODEX_DISABLE_AUTO_UPDATE=1
ADD --checksum=sha256:7417711678b464eee70664126e39e88bb3c84c2928da0e71f14b56e04ff5c09f \
    https://registry.npmjs.org/@openai/codex/-/codex-0.162.1-linux-x64.tgz \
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
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS claude
ENV MAR_NATIVE_VERSION=claude-2.1.296
ENV PATH=/opt/providers/claude:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    DISABLE_AUTOUPDATER=1
ADD --checksum=sha256:24972e3bc859fab2b46ed4c1e51f7d6130f06d3bd550811a114640de3370d0de \
    --chmod=0555 \
    https://downloads.claude.ai/claude-code-releases/2.1.296/linux-x64/claude \
    /opt/providers/claude/claude
RUN chmod -R a-w /opt/providers/claude
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS antigravity
ENV MAR_NATIVE_VERSION=antigravity-1.3.3-5524738307653632
ENV PATH=/opt/providers/antigravity:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    AGY_CLI_DISABLE_AUTO_UPDATE=true
ADD --checksum=sha256:8ee3ca32574c431285efbf4d4732f7f8d53e959370bc4a61646e4fa496f7f2b6 \
    https://storage.googleapis.com/antigravity-public/antigravity-cli/1.3.3-5524738307653632/linux-x64/cli_linux_x64.tar.gz \
    /tmp/agy.tgz
RUN set -eux; \
    mkdir -p /tmp/agy; \
    tar -xzf /tmp/agy.tgz -C /tmp/agy; \
    install -d -m 0755 /opt/providers/antigravity; \
    install -m 0555 /tmp/agy/antigravity /opt/providers/antigravity/agy; \
    rm -rf /tmp/agy /tmp/agy.tgz; \
    chmod -R a-w /opt/providers/antigravity
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS grok
# Bundled native review skills use Python 3 for host setup and cleanup.
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 \
 && rm -rf /var/lib/apt/lists/*
ENV MAR_NATIVE_VERSION=grok-1.0.50
ENV PATH=/opt/providers/grok:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GROK_DISABLE_AUTOUPDATER=true \
    GROK_DISABLE_API_KEY_AUTH=true
ADD --checksum=sha256:c80de0155706ff2d995623887b102f2d0abd2c62b2643dea3a0cebaf7dd724d5 \
    --chmod=0555 \
    https://x.ai/cli/grok-1.0.50-linux-x86_64 \
    /opt/providers/grok/grok
RUN chmod -R a-w /opt/providers/grok
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS muse
ENV MAR_NATIVE_VERSION=muse-1.4.6-R6000.1
ENV PATH=/opt/providers/muse:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    TBH_CREDENTIAL_BACKEND=file \
    TBH_DISABLE_TELEMETRY=1
# Install the raw binary: the shell launcher auto-updates and is not bundled.
ADD --checksum=sha256:82a495542965a5b6256f7acdb81693451c28640a419d5528ad8340ea93f36f6f \
    --chmod=0555 \
    https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.4.6-R6000.1&file=muse-x86-linux \
    /opt/providers/muse/muse
RUN chmod -R a-w /opt/providers/muse
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer
