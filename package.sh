#!/bin/sh
# Build release tarball into ~/workspace/your_files/
set -eu
cd "$(dirname "$0")"
VER=1.0.4
STAGE="dist/zu-ui-$VER"
rm -rf "$STAGE"
mkdir -p "$STAGE"
cp install.sh README.md TEST-REPORT.md "$STAGE/"
cp dist/zu-ui-panel-linux-amd64 dist/zu-ui-panel-linux-arm64 "$STAGE/"
chmod +x "$STAGE/install.sh" "$STAGE/zu-ui-panel-linux-amd64" "$STAGE/zu-ui-panel-linux-arm64"
mkdir -p "$HOME/workspace/your_files"
tar -czf "$HOME/workspace/your_files/zu-ui-$VER.tar.gz" -C dist "zu-ui-$VER"
sha256sum "$HOME/workspace/your_files/zu-ui-$VER.tar.gz"
tar -tzf "$HOME/workspace/your_files/zu-ui-$VER.tar.gz"
