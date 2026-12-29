#!/usr/bin/env bash
# 03-mcp-and-cli.sh: real-hardware runs for gpu-mcp-server and the gpu-metrics
# CLI. About 10 minutes.
#  - gpu-mcp-server tool-call latency over MCP streamable HTTP vs shelling out
#    to nvidia-smi, plus one real response per tool (mcp_tool_outputs.json)
#  - real gpu-metrics CLI output (replaces the simulated output in scripts/demo.sh)
# Run it a second time while 12-scale-run.sh is generating load to get
# "under load" numbers: RESULTS_SUFFIX=-loaded ./03-mcp-and-cli.sh
source "$(dirname "$0")/lib.sh"
need nvidia-smi "this must run on the GPU machine"
need python3 "apt-get install python3"
ensure_go
sfx="${RESULTS_SUFFIX:-}"
out="$RESULTS/mcp$sfx"; mkdir -p "$out"

# gpu-metrics CLI, real output
cd "$REPO_ROOT"
make build-metrics >/dev/null
./bin/gpu-metrics                > "$out/gpu-metrics-table.txt" 2>&1 || true
./bin/gpu-metrics --format json  > "$out/gpu-metrics.json"      2>&1 || true
cat "$out/gpu-metrics-table.txt"

# gpu-mcp-server at a pinned commit (recorded below)
src="${MCP_SRC:-$HOME/gpu-mcp-server}"
[ -d "$src/.git" ] || git clone -q https://github.com/pmady/gpu-mcp-server.git "$src"
git -C "$src" pull -q --ff-only || true
echo "gpu-mcp-server commit: $(git -C "$src" rev-parse HEAD)" | tee "$out/commit.txt"
(cd "$src" && go build -o "$out/gpu-mcp-server" ./cmd/gpu-mcp-server)

PORT="${MCP_PORT:-8090}"
"$out/gpu-mcp-server" --transport http --port "$PORT" > "$out/server.log" 2>&1 &
pid=$!
trap 'kill $pid 2>/dev/null || true' EXIT
for _ in $(seq 20); do curl -fs "http://127.0.0.1:$PORT/healthz" >/dev/null && break; sleep 0.5; done
python3 "$BENCH_DIR/mcp_latency.py" --url "http://127.0.0.1:$PORT/" --out "$out" --n "${MCP_N:-500}"
rm -f "$out/gpu-mcp-server"
log "done: $out"
