#!/usr/bin/env bash
# Runs a session between this source and the last release, both ways round:
# clients and servers upgrade on their own days (docs: guide/self-host).
#
#   scripts/compat.sh            the latest release
#   scripts/compat.sh v0.2.1     a certain one
set -euo pipefail
cd "$(dirname "$0")/.."

repo=${SUB2AGENT_REPO:-yama-lei/sub2agent}
tag=${1:-$(gh release view -R "$repo" --json tagName -q .tagName)}
arch=$(uname -m)
case "$arch" in
  x86_64) arch=amd64 ;;
  aarch64) arch=arm64 ;;
esac
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
gh release download "$tag" -R "$repo" -D "$dir" \
  -p "sub2agent-linux-$arch" -p "sub2agentd-linux-$arch" -p SHA256SUMS
(cd "$dir" && sha256sum -c --ignore-missing SHA256SUMS)
chmod +x "$dir/sub2agent-linux-$arch" "$dir/sub2agentd-linux-$arch"

cd client
run() { cargo test --locked -p sub --test versions; }
echo "== client $tag, this server"
SUB_TEST_CLIENT="$dir/sub2agent-linux-$arch" run
echo "== this client, server $tag"
SUB_TEST_SERVER="$dir/sub2agentd-linux-$arch" run
