FROM node:22-bookworm-slim AS console-builder
WORKDIR /src
RUN corepack enable && corepack prepare pnpm@10 --activate
COPY apps/ma-console/package.json apps/ma-console/pnpm-lock.yaml apps/ma-console/
RUN pnpm --dir /src/apps/ma-console install --frozen-lockfile
COPY apps/ma-console apps/ma-console
RUN pnpm --dir /src/apps/ma-console typecheck && pnpm --dir /src/apps/ma-console build

FROM golang:1.25-bookworm AS go-builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
RUN CGO_ENABLED=0 go build -o /out/oac-server ./cmd/oac-server && \
    CGO_ENABLED=0 go build -o /out/oac-dispatcher ./cmd/oac-dispatcher && \
    CGO_ENABLED=0 go build -o /out/fake-harness ./cmd/fake-harness

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      git && \
    rm -rf /var/lib/apt/lists/*
COPY --from=console-builder /usr/local/bin/node /usr/local/bin/node
COPY --from=go-builder /out/oac-server /usr/local/bin/oac-server
COPY --from=go-builder /out/oac-dispatcher /usr/local/bin/oac-dispatcher
COPY --from=go-builder /out/fake-harness /usr/local/bin/fake-harness
COPY --from=console-builder /src/apps/ma-console/dist /opt/oac/console
ENV OAC_CONSOLE_DIR=/opt/oac/console
EXPOSE 8080 8081 8082
CMD ["oac-server", "-role=all", "-sandbox-provider=none"]
