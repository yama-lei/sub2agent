#!/usr/bin/env bash
# Live demo: run `sub <agent>` inside Docker against a real CLI on this host.
#
#   ./scripts/try-live.sh                # claude, workspace = current dir
#   AGENT=codex ./scripts/try-live.sh
#   WORKDIR=/mnt/data/linux/repos/foo AGENT=pi ./scripts/try-live.sh
#
# The agent process runs on the host (with your account), while every file
# operation / shell command is executed back on this side through Reverse-MCP,
# inside the container at /work (a bind mount of $WORKDIR).
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORKDIR="${WORKDIR:-$PWD}"
AGENT="${AGENT:-claude}"
PORT="${PORT:-8443}"
SERVER_WS="${SERVER_WS:-ws://127.0.0.1:$PORT/v1/session}"
CTR="${CTR:-s2a-demo}"
IMAGE="${IMAGE:-sub2agent-client:dev}"
STATE_DIR="${STATE_DIR:-/tmp/s2a-test}"
TOKEN_FILE="$STATE_DIR/token"
SERVER_CFG="${SERVER_CFG:-$STATE_DIR/server-live.toml}"

mkdir -p "$STATE_DIR"

# Demo server config: same as the repo config, but release session leases fast
# (a per-agent account has max_concurrency=1, so an 8m lingering session would
# make an immediate re-run fail with "no available account").
if [ "$SERVER_CFG" = "$STATE_DIR/server-live.toml" ]; then
  sed 's/^idle_hibernate = .*/idle_hibernate = "5s"/' "$REPO/config.toml" > "$SERVER_CFG"
fi

say() { printf '\033[36m[try-live]\033[0m %s\n' "$*"; }
die() { printf '\033[31m[try-live]\033[0m %s\n' "$*" >&2; exit 1; }

# ---------------------------------------------------------------- 1. binaries
if [ ! -x "$REPO/bin/sub2agentd" ] || [ ! -x "$REPO/bin/sub" ]; then
  say "building binaries"
  ( cd "$REPO" && make build )
fi

# ------------------------------------------------------------------ 2. server
if ! curl -fsS --noproxy '*' -o /dev/null "http://127.0.0.1:$PORT/healthz"; then
  say "starting sub2agentd on 127.0.0.1:$PORT (log: /tmp/sub2agentd.log)"
  ( cd "$REPO" && setsid nohup ./bin/sub2agentd serve --config "$SERVER_CFG" \
      >/tmp/sub2agentd.log 2>&1 </dev/null & )
  for _ in $(seq 1 40); do
    curl -fsS --noproxy '*' -o /dev/null "http://127.0.0.1:$PORT/healthz" && break
    sleep 0.25
  done
  curl -fsS --noproxy '*' -o /dev/null "http://127.0.0.1:$PORT/healthz" \
    || die "server did not come up, see /tmp/sub2agentd.log"
fi

# ------------------------------------------------------------------- 3. token
if [ -s "$TOKEN_FILE" ]; then
  TOKEN="$(cat "$TOKEN_FILE")"
else
  say "creating demo user"
  out="$("$REPO/bin/sub2agentd" user create --config "$SERVER_CFG" \
        --name "demo-$(date +%s)" --agents claude,codex,pi,agy --budget 0)"
  TOKEN="$(printf '%s\n' "$out" | awk '/sub_k_/{print $1}')"
  [ -n "$TOKEN" ] || die "could not parse API key from: $out"
  printf '%s\n' "$TOKEN" > "$TOKEN_FILE"
  chmod 600 "$TOKEN_FILE"
fi

# ---------------------------------------------------------------- 4. accounts
declare -A ACCOUNT_DIR=(
  [claude]="$HOME/.claude"
  [codex]="$HOME/.codex"
  [pi]="$HOME/.pi/agent"
  [agy]="$HOME/.gemini/antigravity-cli"
)
if ! "$REPO/bin/sub2agentd" account ls --config "$SERVER_CFG" \
     | awk -v a="$AGENT" '$2==a && $4=="active" {found=1} END{exit found?0:1}'; then
  dir="${ACCOUNT_DIR[$AGENT]:-}"
  [ -n "$dir" ] && [ -d "$dir" ] || die "no active '$AGENT' account and no local config at '$dir'"
  say "adding account $AGENT -> $dir"
  "$REPO/bin/sub2agentd" account add --config "$SERVER_CFG" \
    --agent "$AGENT" --name "$AGENT-live" --config-dir "$dir" >/dev/null
fi

# ------------------------------------------------------------------- 5. docker
if ! docker image inspect "$IMAGE" >/dev/null 2>&1 || \
   ! docker run --rm --entrypoint /bin/sh "$IMAGE" -c 'true' >/dev/null 2>&1; then
  say "building docker client image"
  tmp="$(mktemp -d)"
  cp "$REPO/bin/sub" "$tmp/sub"
  cat >"$tmp/Dockerfile" <<'EOF'
FROM python:3.11-slim
COPY sub /usr/local/bin/sub
RUN chmod +x /usr/local/bin/sub
WORKDIR /work
CMD ["sleep", "infinity"]
EOF
  docker build -q -t "$IMAGE" "$tmp" >/dev/null
  rm -rf "$tmp"
fi

docker rm -f "$CTR" >/dev/null 2>&1 || true
say "starting container $CTR (mount $WORKDIR -> /work)"
docker run -d --name "$CTR" --network host \
  -v "$WORKDIR:/work" -w /work \
  "$IMAGE" >/dev/null
docker exec "$CTR" sh -c 'mkdir -p /work' >/dev/null 2>&1 || true

# ---------------------------------------------------------------------- 6. go
say "agent=$AGENT  workspace=$WORKDIR  server=$SERVER_WS"
say "本地工具（读写文件/命令）都在容器内的 /work 里执行，也就是你的 $WORKDIR"
say "退出：Ctrl-C 或 /exit"
echo
exec docker exec -it \
  -e SUB2AGENT_TOKEN="$TOKEN" \
  -e TERM=xterm-256color \
  -w /work \
  "$CTR" sub "$AGENT" \
    --server "$SERVER_WS" \
    --token "$TOKEN" \
    --cwd /work \
    --yolo
