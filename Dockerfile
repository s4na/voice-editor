FROM node:24-bookworm-slim AS web
WORKDIR /src/web
RUN npm install --global pnpm@11.25.0
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm build

FROM node:24-bookworm-slim AS codex
RUN npm install --global --prefix /opt/codex-install @openai/codex@0.173.0 \
    && native="$(find /opt/codex-install -type d -name '*-unknown-linux-musl' -print -quit)" \
    && test -n "$native" \
    && mkdir /opt/codex-native \
    && cp -a "$native/." /opt/codex-native/

FROM golang:1.26-bookworm AS go
WORKDIR /src
COPY go.mod ./
COPY . .
COPY --from=web /src/web/dist ./web/dist
RUN CGO_ENABLED=0 go build -trimpath -o /out/voice-editor ./cmd/voice-editor

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install --yes --no-install-recommends ca-certificates git \
    && rm -rf /var/lib/apt/lists/*
COPY --from=codex /opt/codex-native /opt/codex
COPY --from=go /out/voice-editor /usr/local/bin/voice-editor
ENV PATH="/opt/codex/bin:/opt/codex/codex-path:${PATH}" \
    HOME=/tmp \
    CODEX_HOME=/tmp/voice-editor-codex
USER 10001:10001
WORKDIR /workspace
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/voice-editor"]
CMD ["serve", "--workspace", "/workspace", "--listen", ":8080"]
