# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS console-builder
WORKDIR /src
RUN corepack enable && corepack prepare pnpm@10 --activate
COPY apps/ma-console/package.json apps/ma-console/pnpm-lock.yaml apps/ma-console/
RUN pnpm --dir /src/apps/ma-console install --frozen-lockfile
COPY apps/ma-console apps/ma-console
RUN pnpm --dir /src/apps/ma-console typecheck && pnpm --dir /src/apps/ma-console build
# The worker bundle is built with the console's esbuild.
COPY harnesses/builtin harnesses/builtin
RUN cd harnesses/builtin && node build.mjs && rm build.mjs

# The MiniMax Code engine core (@mavis/harness, MIT) is built from the unmodified public source at
# the commit core.lock.json pins, with the repository's own esbuild settings (build/build-core.mjs).
# The source is checked out, not edited; the build output is verified against core.lock.json and the
# stage fails on any drift. The pnpm store is cached in CI to keep the install off the critical path.
FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS mcode-core-builder
WORKDIR /src
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && \
    rm -rf /var/lib/apt/lists/* && corepack enable && corepack prepare pnpm@9.12.0 --activate
COPY harnesses/mcode/core.lock.json harnesses/mcode/core.lock.json
COPY harnesses/mcode/build harnesses/mcode/build
RUN set -eux; \
    commit=$(node -p "require('./harnesses/mcode/core.lock.json').commit"); \
    tag=$(node -p "require('./harnesses/mcode/core.lock.json').tag"); \
    git clone --depth 1 --branch "$tag" https://github.com/MiniMax-AI/minimax-code checkout; \
    test "$(git -C checkout rev-parse HEAD)" = "$commit"; \
    cd checkout && pnpm install --frozen-lockfile --ignore-scripts --filter '@mavis/harness...' --filter minimax-code
RUN node harnesses/mcode/build/build-core.mjs checkout harnesses/mcode/core harnesses/mcode/core.lock.json

FROM --platform=$BUILDPLATFORM golang:1.25-bookworm AS go-builder
ARG TARGETOS TARGETARCH BUILDARCH
ENV GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
COPY plugins plugins
# MicroSandbox needs cgo and exists for amd64 only, so it is compiled in when amd64 is built
# on amd64. Every other build leaves it out, and the binary says so when asked for it.
RUN if [ "$TARGETARCH" = amd64 ] && [ "$BUILDARCH" = amd64 ]; then cgo=1 tags="microsandbox microsandbox_ffi_path"; else cgo=0 tags=; fi && \
    CGO_ENABLED=$cgo go build -tags "$tags" -o /out/oac-server ./cmd/oac-server && \
    CGO_ENABLED=$cgo go build -tags "$tags" -o /out/oac-dispatcher ./cmd/oac-dispatcher && \
    CGO_ENABLED=0 go build -o /out/oac-feishu ./cmd/oac-feishu

# The MicroSandbox runtime (amd64 only): the msb command, the kernel library it loads and the
# SDK's native library. They come from release oac-v0.8.5-1 of the fork that go.mod replaces
# the SDK with; the release is cut from the commit go.mod pins.
FROM --platform=$BUILDPLATFORM debian:bookworm-slim AS msb-runtime
ARG TARGETARCH
ADD --checksum=sha256:58869ddc47834229cfecbffae9fdcb8e3a832a40b8b9719f9c21d3315b652659 \
    https://github.com/SaladDay/microsandbox/releases/download/oac-v0.8.5-1/libmicrosandbox_go_ffi-linux-amd64.so /dl/ffi.so
ADD --checksum=sha256:e227f66f4d15d25560e41044ed0a5bc3dd980d14a2cd6cacdf542bef539d8199 \
    https://github.com/SaladDay/microsandbox/releases/download/oac-v0.8.5-1/microsandbox-linux-x86_64.tar.gz /dl/msb.tar.gz
RUN mkdir -p /opt/oac/msb && if [ "$TARGETARCH" = amd64 ]; then \
      cd /opt/oac/msb && mkdir bin lib ffi && \
      tar -xzf /dl/msb.tar.gz -C bin msb && tar -xzf /dl/msb.tar.gz -C lib libkrunfw.so.5.6.1 && \
      ln -s libkrunfw.so.5.6.1 lib/libkrunfw.so.5 && ln -s libkrunfw.so.5 lib/libkrunfw.so && \
      install -m 755 /dl/ffi.so ffi/libmicrosandbox_go_ffi.so && chmod 755 bin/msb lib/libkrunfw.so.5.6.1; \
    fi

# Node.js and npm are taken from here, for the platform the image runs on.
FROM node:22-bookworm-slim AS node-runtime

# This image runs the server and is also what the installer starts sandboxes from, so it
# carries the tools an agent reaches for first: Python, Node.js with npm, git, curl.
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      jq \
      procps \
      python3 \
      python3-pip \
      python3-venv \
      ripgrep \
      unzip && \
    rm -rf /var/lib/apt/lists/* && \
    useradd --system --uid 10001 --create-home --home-dir /var/lib/oac oac && \
    install -d -o oac -g oac /var/lib/oac-dispatcher /var/lib/oac-edge /var/lib/oac-msb
COPY --from=node-runtime /usr/local/bin/node /usr/local/bin/node
COPY --from=node-runtime /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm && \
    ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
COPY --from=go-builder /out/oac-server /usr/local/bin/oac-server
COPY --from=go-builder /out/oac-dispatcher /usr/local/bin/oac-dispatcher
COPY --from=go-builder /out/oac-feishu /usr/local/bin/oac-feishu
COPY --from=msb-runtime /opt/oac/msb /opt/oac/msb
COPY --from=console-builder /src/apps/ma-console/dist /opt/oac/console
COPY --from=console-builder /src/harnesses/builtin /opt/oac/harnesses/builtin
# The mcode engine: its adapter driver and worker, and the core the core-builder stage built and
# verified against core.lock.json.
COPY harnesses/mcode /opt/oac/harnesses/mcode
COPY --from=mcode-core-builder /src/harnesses/mcode/core /opt/oac/harnesses/mcode/core
# The harness manifest lists what the image bundles, sealed with the digests of these files.
COPY harnesses/harnesses.json /opt/oac/harnesses/harnesses.json
RUN oac-server -seal-harness-manifest /opt/oac/harnesses/harnesses.json
ENV OAC_CONSOLE_DIR=/opt/oac/console \
    OAC_HARNESS_MANIFEST=/opt/oac/harnesses/harnesses.json \
    OAC_DEFAULT_HARNESS=builtin \
    OAC_MSB_RUNTIME=/opt/oac/msb \
    MICROSANDBOX_FFI_PATH=/opt/oac/msb/ffi/libmicrosandbox_go_ffi.so
# Runs as a normal user. The state directories exist so that the volumes mounted there,
# by the installer and the mode C and D Compose files, are writable.
USER oac
WORKDIR /var/lib/oac
EXPOSE 8080 8081 8082
CMD ["oac-server", "-role=all", "-sandbox-provider=none"]
