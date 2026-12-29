#!/usr/bin/env bash
set -euo pipefail

INSTALL_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
BIN_NAME="${BIN_NAME:-zerven}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

mkdir -p "$INSTALL_DIR"
cd "$SCRIPT_DIR"

echo "==> Running go vet & race-detector unit tests..."
go vet ./...
go test -v -race ./...

echo "==> Building zero-dependency static binary -> $INSTALL_DIR/$BIN_NAME"
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$INSTALL_DIR/$BIN_NAME" .
chmod +x "$INSTALL_DIR/$BIN_NAME"

echo "==> Installed: $("$INSTALL_DIR/$BIN_NAME" -version)"
echo "Try running: $BIN_NAME --help"
