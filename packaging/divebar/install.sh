#!/bin/sh
# divebar installer: downloads the latest divebar binary from GitHub Releases,
# installs it to ~/.local/bin/divebar, and runs the interactive setup.
set -eu

REPO="${DIVEBAR_REPO:-staccDOTsol/unreal-agent}"
BIN_DIR="${DIVEBAR_BIN_DIR:-$HOME/.local/bin}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "divebar: unsupported OS $(uname -s) — use the Windows zip or build from source" >&2; exit 1 ;;
esac

case "$(uname -m)" in
  arm64|aarch64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo "divebar: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

tag="${DIVEBAR_TAG:-}"
if [ -z "$tag" ]; then
  tag="$(curl -fsSL "https://api.github.com/repos/$REPO/releases?per_page=100" |
    grep -o -E '"(tag_name|created_at)": *"[^"]*"' |
    sed 's/"tag_name": *"//; s/"created_at": *"//; s/"$//' |
    awk '/^divebar-/ {t=$0; next} {if (t != "") {print $0 "\t" t; t=""}}' |
    sort -r | head -n 1 | cut -f2)"
fi
if [ -z "$tag" ]; then
  echo "divebar: no divebar release found on $REPO yet" >&2
  exit 1
fi

asset="divebar_${os}_${arch}.tar.gz"
url="https://github.com/$REPO/releases/download/$tag/$asset"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
echo "downloading $asset ($tag)"
curl -fsSL "$url" -o "$tmp/$asset"
curl -fsSL "https://github.com/$REPO/releases/download/$tag/SHA256SUMS" -o "$tmp/SHA256SUMS" 2>/dev/null || true
if [ -s "$tmp/SHA256SUMS" ]; then
  expected="$(grep " $asset\$" "$tmp/SHA256SUMS" | awk '{print $1}' | head -n 1 || true)"
  if [ -n "$expected" ]; then
    actual="$(shasum -a 256 "$tmp/$asset" 2>/dev/null | awk '{print $1}' || sha256sum "$tmp/$asset" | awk '{print $1}')"
    [ "$expected" = "$actual" ] || { echo "divebar: checksum mismatch for $asset" >&2; exit 1; }
  fi
fi
tar -xzf "$tmp/$asset" -C "$tmp"
mkdir -p "$BIN_DIR"
install -m 0755 "$tmp/divebar" "$BIN_DIR/divebar"
echo "installed $BIN_DIR/divebar"
case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) echo "note: $BIN_DIR is not on PATH; add: export PATH=\"$BIN_DIR:\$PATH\"" ;;
esac
if [ -t 0 ] && [ -t 1 ]; then
  exec "$BIN_DIR/divebar" install
fi
echo "run: divebar install    # setup + config"
