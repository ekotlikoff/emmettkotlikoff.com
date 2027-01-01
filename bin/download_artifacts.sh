#!/bin/bash
set -euo pipefail

# Downloads artifacts from artifact repo

sudo install -d -o root -g ekotlikoff -m 0755 /home/ekotlikoff/bin

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

aws s3 cp s3://ekotlikoff-codebuild/emmettkotlikoff/watcher "$TMP_DIR/watcher"
aws s3 cp s3://ekotlikoff-codebuild/emmettkotlikoff/website "$TMP_DIR/website"
aws s3 cp s3://ekotlikoff-codebuild/emmettkotlikoff/gochessclient.wasm "$TMP_DIR/gochessclient.wasm"
aws s3 cp s3://ekotlikoff-codebuild/emmettkotlikoff/gopokerclient.wasm "$TMP_DIR/gopokerclient.wasm"
aws s3 cp s3://ekotlikoff-codebuild/rustchess/chess_engine "$TMP_DIR/chess_engine"

sudo install -o root -g root -m 0750 "$TMP_DIR/watcher" /usr/local/bin/watcher
sudo install -o root -g ekotlikoff -m 0755 "$TMP_DIR/website" /home/ekotlikoff/bin/website
sudo install -o root -g ekotlikoff -m 0644 "$TMP_DIR/gochessclient.wasm" /home/ekotlikoff/bin/gochessclient.wasm
sudo install -o root -g ekotlikoff -m 0644 "$TMP_DIR/gopokerclient.wasm" /home/ekotlikoff/bin/gopokerclient.wasm
sudo install -o root -g ekotlikoff -m 0755 "$TMP_DIR/chess_engine" /home/ekotlikoff/bin/chess_engine

