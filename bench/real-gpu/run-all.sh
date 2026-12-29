#!/usr/bin/env bash
# run-all.sh PHASE: the whole plan in the order it should run on one
# "Kubernetes on GPU" server. Run inside tmux so a dropped browser tab does
# not kill a run:  tmux new -s bench   (reattach: tmux attach -t bench)
#
#   host     00 + 01 + 02 + 03            ~30 min   (before k8s load exists)
#   k8s      10 + 11 (0.5B) + 4 modes x5  ~3 h
#   model2   11 (1.5B) + queue modes x5   ~1.5 h
#   fair     prom-queue again at 5 s scrape (answers "just scrape faster")  ~40 min
#   loaded   03 again while load runs     ~15 min
set -euo pipefail
cd "$(dirname "$0")"
RUNS="${RUNS:-5}"
case "${1:-}" in
  host)   ./00-env.sh; ./01-nvml.sh; ./02-grpc.sh; ./03-mcp-and-cli.sh ;;
  k8s)    ./10-k8s-setup.sh; ./11-vllm-up.sh Qwen/Qwen2.5-0.5B-Instruct
          for m in kgs-queue prom-queue kgs-util dcgm-util; do ./12-scale-run.sh "$m" "$RUNS"; done ;;
  model2) ./11-vllm-up.sh Qwen/Qwen2.5-1.5B-Instruct
          for m in kgs-queue prom-queue; do ./12-scale-run.sh "$m" "$RUNS"; done ;;
  fair)   PROM_SCRAPE=5s ./10-k8s-setup.sh
          MODE_LABEL=prom-queue-5s ./12-scale-run.sh prom-queue "$RUNS" ;;
  loaded) ( python3 ./scalewatch.py run --mode loaded-probe --model "$(kubectl -n bench get deploy vllm -o jsonpath='{.spec.template.spec.containers[0].args[1]}')" \
              --run 0 --out "/tmp/loaded-probe" --timeout 240 --scale-in-timeout 5 || true ) &
          sleep 20; RESULTS_SUFFIX=-loaded ./03-mcp-and-cli.sh; wait ;;
  *) echo "usage: $0 host|k8s|model2|fair|loaded"; exit 1 ;;
esac
