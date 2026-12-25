#!/bin/sh
# Installs the crab binary from the latest GitHub release, checksum checked.
#   curl -fsSL https://raw.githubusercontent.com/DoctorPok42/crab/main/install.sh | sh
# CRAB_VERSION=0.3.0 picks a release; CRAB_INSTALL_DIR=/somewhere picks the folder
# (default: /usr/local/bin when writable, else ~/.local/bin). Linux and macOS; Windows: see the README.
set -eu
# Everything runs from main, called on the last line: a download cut halfway runs nothing.

repo=DoctorPok42/crab

fail() {
  echo "crab install: $*" >&2
  exit 1
}

# fetch URL FILE, with curl or, on Alpine and BusyBox, wget. Release assets redirect to GitHub's CDN:
# curl follows that only over HTTPS. shortcut: BusyBox wget has no option to restrict redirects or protocols;
# the URLs are fixed https ones, and the archive is checked against checksums.txt anyway.
fetch() {
  local src=$1 dest=$2
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 -o "$dest" "$src"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$dest" "$src"
  else
    fail "needs curl or wget"
  fi
}

sha256() {
  local file=$1
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | cut -d' ' -f1
  else
    shasum -a 256 "$file" | cut -d' ' -f1 # macOS
  fi
}

main() {
  case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) fail "$(uname -s) is not supported by this script: download crab from https://github.com/$repo/releases" ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "no crab build for $(uname -m)" ;;
  esac

  version=${CRAB_VERSION:-}
  if [ -z "$version" ]; then
    # /releases/latest redirects to /releases/tag/vX.Y.Z: no API call, so no rate limit. curl is told not to
    # follow the redirect (it only reports where it leads); wget (BusyBox, which has no such option) follows it.
    if command -v curl >/dev/null 2>&1; then
      url=$(curl -fsSI --proto '=https' --tlsv1.2 -o /dev/null -w '%{redirect_url}' "https://github.com/$repo/releases/latest")
    else
      url=$(wget -S --spider "https://github.com/$repo/releases/latest" 2>&1 | sed -n 's/^ *[Ll]ocation: *//p' | tail -n 1)
    fi
    url=$(printf '%s' "$url" | tr -d '\r')
    case "$url" in
      */tag/v*) version=${url##*/tag/v} ;;
      *) fail "cannot find the latest release (GitHub did not redirect): set CRAB_VERSION=x.y.z" ;;
    esac
  fi
  version=${version#v}
  # The version ends up in a URL and a file name, and comes from the environment or from a redirect: only
  # what a release number is made of, so nothing else can be smuggled into them.
  case "$version" in
    "" | *[!0-9A-Za-z.+-]*) fail "invalid version '$version'" ;;
    *) ;; # a plain release number
  esac

  archive="crab_${version}_${os}_${arch}.tar.gz"
  base="https://github.com/$repo/releases/download/v$version"
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT

  echo "› crab $version ($os/$arch)"
  fetch "$base/$archive" "$tmp/$archive" || fail "cannot download $base/$archive"
  fetch "$base/checksums.txt" "$tmp/checksums.txt" || fail "cannot download the checksums"
  want=$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/checksums.txt")
  [ -n "$want" ] || fail "$archive is not in checksums.txt"
  [ "$(sha256 "$tmp/$archive")" = "$want" ] || fail "checksum mismatch for $archive: not installed"
  tar -xzf "$tmp/$archive" -C "$tmp" crab

  dir=${CRAB_INSTALL_DIR:-}
  if [ -z "$dir" ]; then
    if [ -w /usr/local/bin ]; then dir=/usr/local/bin; else dir="$HOME/.local/bin"; fi
  fi
  mkdir -p "$dir"
  cp "$tmp/crab" "$dir/crab.tmp" && chmod 755 "$dir/crab.tmp" && mv "$dir/crab.tmp" "$dir/crab"
  echo "✓ installed $dir/crab"
  case ":$PATH:" in
    *":$dir:"*) ;;
    *) echo "! $dir is not in your PATH: add it, e.g. export PATH=\"$dir:\$PATH\"" ;;
  esac
}

main "$@"
