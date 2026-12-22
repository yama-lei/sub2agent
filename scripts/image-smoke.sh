#!/bin/sh
# Verify an image as its actual service user. A private build umask used
# to leave root-only clients in the image and stop sub2agentd at startup.
set -eu
image=${1:?usage: scripts/image-smoke.sh IMAGE}
docker run --rm --network none --entrypoint sh "$image" -ec '
    test "$(id -u)" != 0
    sub2agentd --version
    test -x /etc/sub2agent
    test -r /etc/sub2agent/config.toml
    cd /usr/local/share/sub2agent
    for file in LICENSE THIRD_PARTY_NOTICES; do
        test -r "$file" || { echo "unreadable $file" >&2; exit 1; }
    done
    for os in linux darwin windows; do
        ext=
        if [ "$os" = windows ]; then ext=.exe; fi
        for arch in amd64 arm64; do
            file=clients/sub2agent-$os-$arch$ext
            test -s "$file" && test -r "$file" || { echo "unreadable $file" >&2; exit 1; }
        done
    done
'
