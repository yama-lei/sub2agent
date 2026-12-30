#!/bin/sh
# sub2agent client installer for Linux and macOS, served by a sub2agentd.
#
#   curl -fsSL __SUB2AGENT_BASE__/install.sh | sh
#   curl -fsSL __SUB2AGENT_BASE__/install.sh | SUB2AGENT_TOKEN=sub_k_... sh
#
# Puts sub2agent (and a `sub` link to it) in ~/.local/bin, or in
# $SUB2AGENT_INSTALL_DIR. With SUB2AGENT_TOKEN set it also points the
# client at this server with that key; SUB2AGENT_AGENT sets the default
# agent. Each binary is checked against this server's SHA256SUMS.
set -eu

BASE="__SUB2AGENT_BASE__"
DIR="${SUB2AGENT_INSTALL_DIR:-$HOME/.local/bin}"

say() { printf '%s\n' "$*"; }
die() { printf 'sub2agent install: %s\n' "$*" >&2; exit 1; }

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) die "this script is for Linux and macOS; on Windows run: irm $BASE/install.ps1 | iex" ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) die "no client is built for $(uname -m)" ;;
esac
name="sub2agent-$os-$arch"

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --proto '=https,http' -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    die "need curl or wget"
  fi
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    die "need sha256sum or shasum to check the download"
  fi
}

tmp="$(mktemp -d 2>/dev/null || mktemp -d -t sub2agent)"
trap 'rm -rf "$tmp"' EXIT INT TERM

say "Downloading $name from $BASE"
fetch "$BASE/download/$name" "$tmp/$name"
fetch "$BASE/download/SHA256SUMS" "$tmp/SHA256SUMS"
want="$(awk -v n="$name" '$2 == n || $2 == "*" n {print $1}' "$tmp/SHA256SUMS")"
got="$(sha256 "$tmp/$name")"
[ -n "$want" ] || die "$name is not in SHA256SUMS"
[ "$want" = "$got" ] || die "checksum mismatch for $name (want $want, got $got)"

mkdir -p "$DIR"
chmod 0755 "$tmp/$name"
mv -f "$tmp/$name" "$DIR/sub2agent"
ln -sf sub2agent "$DIR/sub"
say "Installed $DIR/sub2agent (and $DIR/sub)"

if [ -n "${SUB2AGENT_TOKEN:-}" ]; then
  if [ -n "${SUB2AGENT_AGENT:-}" ]; then
    "$DIR/sub2agent" init --server "$BASE" --agent "$SUB2AGENT_AGENT"
  else
    "$DIR/sub2agent" init --server "$BASE"
  fi
else
  say "Next: $DIR/sub login, and paste the login string from $BASE"
fi

case ":$PATH:" in
  *":$DIR:"*) say "Run: sub claude" ;;
  *)
    case "${SHELL:-}" in
      */zsh) rc="$HOME/.zshrc" ;;
      */bash) rc="$HOME/.bashrc" ;;
      *) rc="$HOME/.profile" ;;
    esac
    say ""
    say "$DIR is not on your PATH. Add it:"
    say "  echo 'export PATH=\"$DIR:\$PATH\"' >> $rc && . $rc"
    say "Then run: sub claude"
    ;;
esac
