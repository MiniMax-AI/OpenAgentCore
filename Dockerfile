FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS console-builder
WORKDIR /src
RUN corepack enable && corepack prepare pnpm@10 --activate
COPY apps/ma-console/package.json apps/ma-console/pnpm-lock.yaml apps/ma-console/
RUN pnpm --dir /src/apps/ma-console install --frozen-lockfile
COPY apps/ma-console apps/ma-console
RUN pnpm --dir /src/apps/ma-console typecheck && pnpm --dir /src/apps/ma-console build
# The worker bundle is built with the console's esbuild.
COPY harnesses/minimax-code harnesses/minimax-code
RUN cd harnesses/minimax-code && node build.mjs && rm build.mjs

FROM --platform=$BUILDPLATFORM golang:1.25-bookworm AS go-builder
ARG TARGETOS TARGETARCH
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
RUN go build -o /out/oac-server ./cmd/oac-server && \
    go build -o /out/oac-dispatcher ./cmd/oac-dispatcher && \
    go build -o /out/fake-harness ./cmd/fake-harness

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
      unzip && \
    rm -rf /var/lib/apt/lists/* && \
    useradd --system --uid 10001 --create-home --home-dir /var/lib/oac oac && \
    install -d -o oac -g oac /var/lib/oac-dispatcher /var/lib/oac-edge
COPY --from=node-runtime /usr/local/bin/node /usr/local/bin/node
COPY --from=node-runtime /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm && \
    ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
COPY --from=go-builder /out/oac-server /usr/local/bin/oac-server
COPY --from=go-builder /out/oac-dispatcher /usr/local/bin/oac-dispatcher
COPY --from=go-builder /out/fake-harness /usr/local/bin/fake-harness
COPY --from=console-builder /src/apps/ma-console/dist /opt/oac/console
COPY --from=console-builder /src/harnesses/minimax-code /opt/oac/harnesses/minimax-code
ENV OAC_CONSOLE_DIR=/opt/oac/console \
    OAC_MINIMAX_CODE_DIR=/opt/oac/harnesses/minimax-code
# Runs as a normal user. The two state directories exist so that the volumes the mode B, C
# and D Compose files mount there are writable.
USER oac
WORKDIR /var/lib/oac
EXPOSE 8080 8081 8082
CMD ["oac-server", "-role=all", "-sandbox-provider=none"]
