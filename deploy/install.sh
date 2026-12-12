#!/usr/bin/env bash
# Install go-brain on a fresh Linux VM: Docker (if missing), a generated .env,
# and the go-brain + Caddy stack with automatic HTTPS.
#
#   git clone https://github.com/jacobzirbel/go-brain && cd go-brain
#   sudo ./deploy/install.sh brain.example.com
#
# Before running: point the domain's DNS at this machine and open ports 80/443.
# Re-running is safe: an existing .env is kept, and the stack is updated.
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ $EUID -ne 0 ]]; then
  echo "Run as root (sudo $0 $*)." >&2
  exit 1
fi

if ! command -v docker >/dev/null 2>&1; then
  echo "Installing Docker…"
  curl -fsSL https://get.docker.com | sh
fi
if ! docker compose version >/dev/null 2>&1; then
  echo "docker compose plugin is missing; install it and re-run." >&2
  exit 1
fi

gen() { head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n'; }

if [[ ! -f .env ]]; then
  domain="${1:-}"
  if [[ -z "$domain" ]]; then
    read -rp "Domain for this server (DNS must already point here): " domain
  fi
  [[ -n "$domain" ]] || { echo "A domain is required." >&2; exit 1; }
  secret="$(gen)"
  password="$(gen | cut -c1-20)"
  umask 077
  cat > .env <<ENV
DOMAIN=$domain
SECRET_KEY=$secret
FRONTEND_PASSWORD=$password
ENV
  created=1
else
  echo "Keeping existing .env"
  created=0
fi

if docker compose pull --quiet go-brain 2>/dev/null; then
  docker compose up -d
else
  echo "No published image reachable; building from source (a few minutes)…"
  docker compose up -d --build
fi

# shellcheck disable=SC1091
source .env
cat <<MSG

go-brain is starting at https://$DOMAIN (the certificate can take a minute).

  MCP server URL:   https://$DOMAIN/mcp
  Review UI:        https://$DOMAIN/ui/
MSG
if [[ $created -eq 1 ]]; then
  cat <<MSG
  Secret key:       $SECRET_KEY
  UI password:      $FRONTEND_PASSWORD

Both are saved in $(pwd)/.env. Store them in a password manager.
MSG
fi
cat <<MSG

Add the MCP server URL as a custom connector in Claude, and enter the secret
key when the authorize page asks for it.
Logs: docker compose logs -f go-brain
MSG
