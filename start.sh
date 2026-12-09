#!/usr/bin/env bash
set -euo pipefail

if docker compose version >/dev/null 2>&1; then
    COMPOSE_CMD="docker compose"
elif command -v docker-compose >/dev/null 2>&1; then
    COMPOSE_CMD="docker-compose"
else
    echo "Error: neither 'docker compose' nor 'docker-compose' is installed." >&2
    exit 1
fi

echo "Building and starting Weather Tracker stack (DB, Migrations, Tests, Backend, Frontend)..."
echo "Frontend will be available at: http://localhost:3000"
echo "Backend API / Swagger at:     http://localhost:8080/docs/index.html"

$COMPOSE_CMD up --build
