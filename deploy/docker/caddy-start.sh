#!/bin/sh
# Starts the Caddy front of compose.yaml. SUB2AGENT_HOST is the address
# clients reach: a domain, an IP, or empty for this host's public IPv4
# (asked of api.ipify.org once per start). Its kind picks the certificate.
set -eu

host=${SUB2AGENT_HOST:-}
if [ -z "$host" ]; then
	host=$(wget -qO- -T 10 https://api.ipify.org 2>/dev/null || true)
	case $host in
	'' | *[!0-9.]*)
		echo "sub2agent: could not find this host's public IP; serving https://localhost only." >&2
		echo "sub2agent: set SUB2AGENT_HOST (a domain or IP) in .env and run docker compose up -d again." >&2
		host=localhost
		;;
	*) echo "sub2agent: SUB2AGENT_HOST not set; using this host's public IP $host" >&2 ;;
	esac
fi

case $host in
localhost | 127.*) tls=internal ;;
*:* | *[!0-9.]*)
	case $host in
	*:*) tls=ip ;; # IPv6
	*) tls=auto ;; # a domain
	esac
	;;
*) tls=ip ;;
esac

echo "sub2agent: clients connect to wss://$host (certificate: $tls)" >&2
export SUB2AGENT_HOST="$host" SUB2AGENT_TLS="$tls"
exec caddy run --config /etc/caddy/Caddyfile --adapter caddyfile
