#!/usr/bin/env bash
# 01-nvml.sh: time each NVML call the scaler makes, and the scaler's full
# per-device read, on GPU 0. Replaces the estimated table in BENCHMARKS.md.
# About 5 minutes. Output: $RESULTS/nvml_latency.csv
source "$(dirname "$0")/lib.sh"
need nvidia-smi "this must run on the GPU machine"
ensure_go

cd "$REPO_ROOT"
log "NVML latency, ${BENCH_ITERATIONS:-5000} iterations per fast call"
BENCH_OUT="$RESULTS" go test -count=1 -tags nvmlbench -run TestNVMLLatency -v -timeout 30m \
  ./bench/real-gpu/nvmlbench/ 2>&1 | tee "$RESULTS/nvml_latency.log"
log "done: $RESULTS/nvml_latency.csv"
