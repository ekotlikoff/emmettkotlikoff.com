#!/bin/bash
set -euo pipefail

# Builds binaries from source

BUILD_DIR="$(mktemp -d)"
trap 'rm -rf "$BUILD_DIR"' EXIT

git clone https://github.com/ekotlikoff/emmettkotlikoff.com.git "$BUILD_DIR/emmettkotlikoff.com"
(
  cd "$BUILD_DIR/emmettkotlikoff.com"
  /usr/local/go/bin/go generate github.com/ekotlikoff/emmettkotlikoff.com/cmd/website
  GOARCH=wasm GOOS=js /usr/local/go/bin/go build -o "$BUILD_DIR/gochessclient.wasm" -tags webclient github.com/ekotlikoff/gochess/internal/client/web
  GOARCH=wasm GOOS=js /usr/local/go/bin/go build -o "$BUILD_DIR/gopokerclient.wasm" -tags webclient github.com/ekotlikoff/gopoker/internal/client/web
  /usr/local/go/bin/go build -o "$BUILD_DIR/website" github.com/ekotlikoff/emmettkotlikoff.com/cmd/website
  /usr/local/go/bin/go build -o "$BUILD_DIR/watcher" github.com/ekotlikoff/emmettkotlikoff.com/cmd/watcher
)

# Install rust https://www.rust-lang.org/tools/install
RUSTUP_INIT="$BUILD_DIR/rustup-init.sh"
curl --proto '=https' --tlsv1.2 -fsSL https://sh.rustup.rs -o "$RUSTUP_INIT"
sh "$RUSTUP_INIT" -y
sudo yum install -y gcc
git clone https://github.com/ekotlikoff/rustchess.git "$BUILD_DIR/rustchess"
(
  cd "$BUILD_DIR/rustchess"
  "$HOME/.cargo/bin/cargo" build --release
)

sudo install -d -o root -g ekotlikoff -m 0755 /home/ekotlikoff/bin
sudo install -o root -g root -m 0750 "$BUILD_DIR/watcher" /usr/local/bin/watcher
sudo install -o root -g ekotlikoff -m 0755 "$BUILD_DIR/website" /home/ekotlikoff/bin/website
sudo install -o root -g ekotlikoff -m 0644 "$BUILD_DIR/gochessclient.wasm" /home/ekotlikoff/bin/gochessclient.wasm
sudo install -o root -g ekotlikoff -m 0644 "$BUILD_DIR/gopokerclient.wasm" /home/ekotlikoff/bin/gopokerclient.wasm
sudo install -o root -g ekotlikoff -m 0755 "$BUILD_DIR/rustchess/target/release/chess_engine" /home/ekotlikoff/bin/chess_engine

