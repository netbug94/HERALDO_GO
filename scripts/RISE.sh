#!/usr/bin/env bash
# Builds and starts Heraldo.
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose up -d --build
docker compose ps
