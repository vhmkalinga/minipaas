# --- dashboard ---------------------------------------------------------------
FROM node:22-alpine AS web
WORKDIR /web
RUN corepack enable && corepack prepare pnpm@9.15.0 --activate
COPY web/package.json web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm run build

# --- control plane -----------------------------------------------------------
FROM golang:1.23-alpine AS go
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /minipaas ./cmd/minipaas

# --- runtime -----------------------------------------------------------------
# git serves pushes, the docker CLI + buildx run builds against the host
# daemon through the mounted socket, nixpacks detects stacks.
FROM alpine:3.20
RUN apk add --no-cache git docker-cli docker-cli-buildx ca-certificates bash curl \
 && curl -fsSL https://nixpacks.com/install.sh | bash \
 && nixpacks --version
COPY --from=go /minipaas /usr/local/bin/minipaas
COPY --from=web /web/dist /app/web
ENV MINIPAAS_DATA=/data MINIPAAS_WEB_DIR=/app/web MINIPAAS_LISTEN=:8080
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["minipaas"]
