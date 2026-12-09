#!/bin/sh
# Turn a Clash/mihomo subscription into the sidecar's config: the mixed
# port is 7890 on the container's interfaces (reachable only on the compose
# network, never published) and the external controller is off.
set -eu
[ $# -eq 1 ] || { echo "usage: $0 subscription.yaml > proxy/config.yaml" >&2; exit 2; }
sed -E \
  -e '/^(port|socks-port|redir-port|tproxy-port|mixed-port|allow-lan|bind-address|external-controller|external-ui|secret):/d' \
  "$1" | {
  printf 'mixed-port: 7890\nallow-lan: true\nbind-address: "*"\nexternal-controller: ""\n'
  cat
}
