#!/bin/bash
set -euo pipefail

if tag="$(git describe --tags --abbrev=0 2>/dev/null)"; then
  printf '%s\n' "$tag" > version.txt
else
  printf '%s\n' "0.1.0" > version.txt
fi

