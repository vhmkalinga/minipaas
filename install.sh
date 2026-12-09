#!/usr/bin/env bash
# Sets up minipaas on a fresh Ubuntu/Debian VPS.
#   curl -fsSL <raw url of this file> | sudo DOMAIN=paas.example.com EMAIL=you@example.com bash
set -euo pipefail

: "${DOMAIN:?set DOMAIN, e.g. DOMAIN=paas.example.com}"
EMAIL="${EMAIL:-}"
REPO="${REPO:-https://github.com/vhmkalinga/minipaas.git}"
DIR="${DIR:-/opt/minipaas}"

if ! command -v docker >/dev/null; then
  echo "==> Installing Docker"
  curl -fsSL https://get.docker.com | sh
fi

if [ ! -d "$DIR/.git" ]; then
  echo "==> Cloning $REPO into $DIR"
  git clone "$REPO" "$DIR"
fi
cd "$DIR"

if [ ! -f .env ]; then
  TOKEN="$(openssl rand -hex 24)"
  cat > .env <<ENV
MINIPAAS_DOMAIN=$DOMAIN
MINIPAAS_TOKEN=$TOKEN
MINIPAAS_TLS=acme
MINIPAAS_ACME_EMAIL=$EMAIL
ENV
  chmod 600 .env
  echo "==> Wrote .env. Your admin token: $TOKEN"
fi

echo "==> Building and starting"
docker compose up -d --build

cat <<MSG

minipaas is starting.
  DNS:        A  $DOMAIN    -> this server
              A  *.$DOMAIN  -> this server
  Dashboard:  https://$DOMAIN
  Deploy:     git remote add paas https://$DOMAIN/git/my-app.git && git push paas main
              (password: the token in $DIR/.env)
MSG
