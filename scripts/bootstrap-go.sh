#!/usr/bin/env bash
# Downloads the pinned Go toolchain into .cache/go and checks its sha256.
# Usage: scripts/bootstrap-go.sh [version sha256]   (defaults: the pinned version)
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
version="${1:-1.27.3}"
os="$(uname -s | tr '[:upper:]' '[:lower:]')"
arch="$(uname -m)"; [[ "$arch" == "x86_64" ]] && arch=amd64; [[ "$arch" == "aarch64" ]] && arch=arm64
file="go${version}.${os}-${arch}.tar.gz"
if [[ $# -ge 2 ]]; then
  sum="$2"
elif [[ "$file" == "go1.27.3.darwin-arm64.tar.gz" ]]; then
  sum="dd3908cf20959d798c1e06ebe5b72213f0505ce01373b40ce3110975a6cd99c2"
else
  echo "No pinned sha256 for $file; pass it as the second argument (see go.dev/dl)." >&2
  exit 1
fi
mkdir -p "$root/.cache/dl"
curl -fsSL -o "$root/.cache/dl/$file" "https://go.dev/dl/$file"
echo "$sum  $root/.cache/dl/$file" | shasum -a 256 -c -
rm -rf "$root/.cache/go"
tar -xzf "$root/.cache/dl/$file" -C "$root/.cache"
"$root/.cache/go/bin/go" version
