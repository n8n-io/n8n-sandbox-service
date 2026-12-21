#!/usr/bin/env bash
# Local docker compose with ARCH set and the same -f stack as scripts/run-locally.sh.
set -euo pipefail
cd "$(dirname "$0")/.."

export ARCH
ARCH=$(uname -m | sed 's/aarch64/arm64/' | sed 's/x86_64/amd64/')

COMPOSE_FILES=(-f compose.yaml)
# PRIVILEGED=1 runs the runners privileged on Linux too, for hosts without Sysbox.
if [[ "$(uname)" == "Darwin" ]] || [[ "${PRIVILEGED:-}" == "1" ]]; then
	COMPOSE_FILES+=(-f compose.macos.yaml)
else
	COMPOSE_FILES+=(-f compose.linux.yaml)
fi
COMPOSE_FILES+=(-f compose.tls.yaml)

exec docker compose "${COMPOSE_FILES[@]}" "$@"
