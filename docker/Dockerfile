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
ADD --checksum=sha256:652ce13d93931c3e05822e32d826ac9e0e55186ca3eb863a93e68f4c1526c177 \
    --chmod=0555 \
    https://github.com/conn-castle/agent-layer/releases/download/v1.1.0/al-linux-amd64 \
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
ADD --checksum=sha256:4c806978ffce1cec70853302a56d70ac6da4f19bae7adca4e1a8ab00633dd91d \
    https://github.com/cli/cli/releases/download/v2.103.3/gh_2.103.3_linux_amd64.tar.gz \
    /tmp/gh.tgz
RUN set -eux; \
    tar -xzf /tmp/gh.tgz -C /tmp; \
    install -m 0555 /tmp/gh_2.103.3_linux_amd64/bin/gh /usr/local/bin/gh; \
    rm -rf /tmp/gh.tgz /tmp/gh_2.103.3_linux_amd64
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

# Keep compressed inputs in build cache, outside the loaded runtime image.
FROM scratch AS codex-download
ADD --checksum=sha256:cbc00a26d3d0e2ceefc4be8891f8a81ef1e349b3b175bc0ae308762bc001fd93 \
    https://registry.npmjs.org/@openai/codex/-/codex-0.166.0-linux-x64.tgz \
    /tmp/codex.tgz

FROM runtime-deps AS codex
ENV MAR_NATIVE_VERSION=codex-0.166.0
ENV PATH=/opt/providers/codex:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    CODEX_DISABLE_AUTO_UPDATE=1
RUN --mount=type=bind,from=codex-download,source=/tmp/codex.tgz,target=/tmp/codex.tgz \
    set -eux; \
    mkdir -p /tmp/codex; \
    tar -xzf /tmp/codex.tgz -C /tmp/codex; \
    vendor="$(find /tmp/codex -type d -name x86_64-unknown-linux-musl | head -n 1)"; \
    test -n "$vendor"; \
    install -d -m 0755 /opt/providers/codex/vendor; \
    cp -a "$vendor"/. /opt/providers/codex/vendor/; \
    ln -s vendor/bin/codex /opt/providers/codex/codex; \
    test -x /opt/providers/codex/vendor/bin/codex; \
    rm -rf /tmp/codex; \
    chmod -R a-w /opt/providers/codex
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS claude
ENV MAR_NATIVE_VERSION=claude-2.1.314
ENV PATH=/opt/providers/claude:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    DISABLE_AUTOUPDATER=1
ADD --checksum=sha256:4487042b4c4f5d88d4568f68ae98aae0b1ffae58864cf57fb868641bc5f84594 \
    --chmod=0555 \
    https://downloads.claude.ai/claude-code-releases/2.1.314/linux-x64/claude \
    /opt/providers/claude/claude
RUN chmod a-w /opt/providers/claude
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM scratch AS antigravity-download
ADD --checksum=sha256:d17c426977326361f3d81f3ea22820e967164285923de020247e460dcb9d15c3 \
    https://storage.googleapis.com/antigravity-public/antigravity-cli/1.4.11-5180209989812224/linux-x64/cli_linux_x64.tar.gz \
    /tmp/agy.tgz

FROM runtime-deps AS antigravity
ENV MAR_NATIVE_VERSION=antigravity-1.4.11-5180209989812224
ENV PATH=/opt/providers/antigravity:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    AGY_CLI_DISABLE_AUTO_UPDATE=true
RUN --mount=type=bind,from=antigravity-download,source=/tmp/agy.tgz,target=/tmp/agy.tgz \
    set -eux; \
    mkdir -p /tmp/agy; \
    tar -xzf /tmp/agy.tgz -C /tmp/agy; \
    install -d -m 0755 /opt/providers/antigravity; \
    install -m 0555 /tmp/agy/antigravity /opt/providers/antigravity/agy; \
    rm -rf /tmp/agy; \
    chmod -R a-w /opt/providers/antigravity
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS grok
# Python 3 is supplied by runtime-deps for native skills and stage tools.
ENV MAR_NATIVE_VERSION=grok-1.0.70
ENV PATH=/opt/providers/grok:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GROK_DISABLE_AUTOUPDATER=true \
    GROK_DISABLE_API_KEY_AUTH=true
ADD --checksum=sha256:22d281c5964c5444147328096ba2a221f3f0874c6858e27c825656a80f6e58e9 \
    --chmod=0555 \
    https://x.ai/cli/grok-1.0.70-linux-x86_64 \
    /opt/providers/grok/grok
RUN chmod a-w /opt/providers/grok
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer

FROM runtime-deps AS muse
ENV MAR_NATIVE_VERSION=muse-1.4.14-R7309.1
ENV PATH=/opt/providers/muse:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    TBH_CREDENTIAL_BACKEND=file \
    TBH_DISABLE_TELEMETRY=1
# Install the raw binary: the shell launcher auto-updates and is not bundled.
ADD --checksum=sha256:0809aac7cb58d18f5022b6d05e02aa1974683c0ec430e5f04d25b60ed17de2da \
    --chmod=0555 \
    https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.4.14-R7309.1&file=muse-x86-linux \
    /opt/providers/muse/muse
RUN chmod a-w /opt/providers/muse
COPY schemas /opt/mar/schemas
COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer
