#!/usr/bin/env bash
# Restarts Heraldo without rebuilding it, and picks up any changes to .env.
# Logins, settings and history are kept.
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose up -d --force-recreate --no-build
docker compose ps
