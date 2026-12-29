#!/usr/bin/env bash
# 00-env.sh: record the hardware and software every result was measured on.
# Results without this file are not publishable. Runs in under a minute.
source "$(dirname "$0")/lib.sh"
need nvidia-smi "this must run on the GPU machine"

out="$RESULTS/env"; mkdir -p "$out"
log "writing environment to $out"

nvidia-smi --query-gpu=name,driver_version,memory.total,compute_cap,power.limit,pcie.link.gen.max,pcie.link.width.max,mig.mode.current \
  --format=csv > "$out/gpu.csv" 2>&1 || nvidia-smi --query-gpu=name,driver_version,memory.total --format=csv > "$out/gpu.csv"
nvidia-smi > "$out/nvidia-smi.txt"
nvidia-smi -q | grep -vE 'Serial Number|Board Id|Bus Id|UUID' > "$out/nvidia-smi-q.txt" || true
{
  echo "date_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "kernel: $(uname -r)"
  echo "os: $(. /etc/os-release && echo "$PRETTY_NAME")"
  echo "cpu: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs)"
  echo "vcpus: $(nproc)"
  echo "memory: $(free -h | awk '/Mem:/{print $2}')"
  echo "virtualization: $(systemd-detect-virt 2>/dev/null || echo unknown)"
  echo "cuda (driver max): $(nvidia-smi | grep -oE 'CUDA Version: [0-9.]+' || echo unknown)"
  echo "keda-gpu-scaler commit: $(git -C "$REPO_ROOT" rev-parse HEAD)"
  command -v go      >/dev/null && echo "go: $(go version)"
  command -v kubectl >/dev/null && echo "kubectl: $(kubectl version 2>/dev/null | tr '\n' ' ')"
  command -v k3s     >/dev/null && echo "k3s: $(k3s --version | head -1)"
  command -v docker  >/dev/null && echo "docker: $(docker --version)"
} > "$out/system.txt"

cat "$out/gpu.csv" "$out/system.txt"
log "done. Check gpu.csv: the GPU model, memory and compute capability go in every table caption."
