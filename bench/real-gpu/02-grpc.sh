#!/usr/bin/env bash
# 02-grpc.sh: run the real scaler binary against the GPU and measure what KEDA
# sees: GetMetrics latency (sequential and concurrent) and the process's
# memory footprint. About 5 minutes. Output: grpc_latency.csv, scaler_memory.csv
source "$(dirname "$0")/lib.sh"
need nvidia-smi "this must run on the GPU machine"
ensure_go

cd "$REPO_ROOT"
log "building keda-gpu-scaler"
make build >/dev/null

PORT="${PORT:-6000}"
./bin/keda-gpu-scaler --port "$PORT" --metrics-port 0 --probe-port 0 >"$RESULTS/scaler.log" 2>&1 &
pid=$!
trap 'kill $pid 2>/dev/null || true' EXIT
sleep 3
kill -0 $pid 2>/dev/null || die "scaler exited, see $RESULTS/scaler.log"

rss() { awk '/VmRSS/{print $2}' "/proc/$pid/status"; }
echo "phase,rss_kib" > "$RESULTS/scaler_memory.csv"
echo "idle,$(rss)" >> "$RESULTS/scaler_memory.csv"

BENCH_OUT="$RESULTS" BENCH_GRPC_ADDR="127.0.0.1:$PORT" go test -count=1 -tags nvmlbench \
  -run TestGRPCLatency -v ./bench/real-gpu/nvmlbench/ 2>&1 | tee "$RESULTS/grpc_latency.log"

echo "after_load,$(rss)" >> "$RESULTS/scaler_memory.csv"
cat "$RESULTS/scaler_memory.csv"
log "done: $RESULTS/grpc_latency.csv, scaler_memory.csv"
