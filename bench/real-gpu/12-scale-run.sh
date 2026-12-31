#!/usr/bin/env bash
# 12-scale-run.sh MODE [RUNS]: repeated scale-out runs with one trigger setup.
# Needs 10-k8s-setup.sh and 11-vllm-up.sh first. About 5 minutes per run.
#
# MODE                            trigger                                      signal
#  kgs-queue   keda-gpu-scaler, vllm_queue_depth (engine /metrics at poll time)  queue
#  prom-queue  KEDA prometheus trigger on vllm:num_requests_waiting             queue
#  kgs-util    keda-gpu-scaler, gpu_utilization (NVML at poll time)             util
#  dcgm-util   KEDA prometheus trigger on DCGM_FI_DEV_GPU_UTIL (dcgm-exporter)  util
#
# Every mode uses the same KEDA pollingInterval (POLL, default 5s) and HPA
# behaviour, so the difference between kgs-* and its baseline is the metric path.
# The Prometheus scrape interval is whatever 10-k8s-setup.sh set (PROM_SCRAPE).
source "$(dirname "$0")/lib.sh"
MODE="${1:?usage: 12-scale-run.sh kgs-queue|prom-queue|kgs-util|dcgm-util [RUNS]}"
RUNS="${2:-5}"
LABEL="${MODE_LABEL:-$MODE}"   # e.g. prom-queue-5s for the faster-scrape rerun
POLL="${POLL:-5}"
# Each run measures the first added replica; 2 keeps host RAM (16 GB) safe.
MAX_REPLICAS="${MAX_REPLICAS:-2}"
QUEUE_TARGET="${QUEUE_TARGET:-5}"
UTIL_TARGET="${UTIL_TARGET:-60}"
MODEL="$(kubectl -n bench get deploy vllm -o jsonpath='{.spec.template.spec.containers[0].args[1]}')"
PROM="http://prometheus-server.monitoring.svc.cluster.local:80"
SCALER="keda-gpu-scaler.keda.svc.cluster.local:6000"

case "$MODE" in
  kgs-queue)  signal=queue target=$QUEUE_TARGET trigger="
  - type: external
    metadata:
      scalerAddress: \"$SCALER\"
      metricType: vllm_queue_depth
      vllmEndpoint: \"http://vllm.bench.svc.cluster.local:8000/metrics\"
      targetValue: \"$QUEUE_TARGET\"
      activationThreshold: \"1\"" ;;
  prom-queue) signal=queue target=$QUEUE_TARGET trigger="
  - type: prometheus
    metadata:
      serverAddress: \"$PROM\"
      query: sum(vllm:num_requests_waiting{namespace=\"bench\"})
      threshold: \"$QUEUE_TARGET\"
      activationThreshold: \"1\"" ;;
  kgs-util)   signal=util target=$UTIL_TARGET trigger="
  - type: external
    metadata:
      scalerAddress: \"$SCALER\"
      metricType: gpu_utilization
      targetValue: \"$UTIL_TARGET\"
      activationThreshold: \"5\"" ;;
  # dcgm-exporter 4.x renamed the percent gauge DCGM_FI_DEV_GPU_UTIL to the
  # 0..1 gauge DCGM_FI_DEV_GPU_UTIL_RATIO; accept either.
  dcgm-util)  signal=util target=$UTIL_TARGET trigger="
  - type: prometheus
    metadata:
      serverAddress: \"$PROM\"
      query: avg(DCGM_FI_DEV_GPU_UTIL) or (avg(DCGM_FI_DEV_GPU_UTIL_RATIO) * 100)
      threshold: \"$UTIL_TARGET\"
      activationThreshold: \"5\"" ;;
  *) die "unknown mode $MODE" ;;
esac

log "mode=$MODE model=$MODEL runs=$RUNS poll=${POLL}s"
kubectl -n bench delete scaledobject --all --wait=true >/dev/null 2>&1 || true
kubectl -n bench scale deploy/vllm --replicas=1 >/dev/null
kubectl -n bench rollout status deploy/vllm --timeout=20m >/dev/null

kubectl apply -f - <<EOF
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata: {name: vllm, namespace: bench}
spec:
  scaleTargetRef: {name: vllm}
  pollingInterval: $POLL
  cooldownPeriod: 30
  minReplicaCount: 1
  maxReplicaCount: $MAX_REPLICAS
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleUp:   {stabilizationWindowSeconds: 0}
        scaleDown: {stabilizationWindowSeconds: 30}
  triggers:$trigger
EOF
kubectl -n bench wait --for=condition=Ready scaledobject/vllm --timeout=2m >/dev/null \
  || die "ScaledObject not Ready: $(kubectl -n bench describe scaledobject vllm | tail -5)"
kubectl -n bench get scaledobject vllm -o yaml > "$RESULTS/scaledobject-$LABEL.yaml"

for i in $(seq 1 "$RUNS"); do
  # Start every run from the same state: one Ready replica, empty queue.
  kubectl -n bench rollout status deploy/vllm --timeout=10m >/dev/null
  # JITTER=N adds a random 0..N-1 s to the settle time so runs do not all start
  # at the same phase of the 15 s Prometheus scrape and HPA sync cycles.
  settle="${SETTLE:-20}"
  if [ "${JITTER:-0}" -gt 0 ]; then settle=$(( settle + RANDOM % JITTER )); fi
  sleep "$settle"
  log "run $i/$RUNS (settle ${settle}s)"
  python3 "$BENCH_DIR/scalewatch.py" run --mode "$LABEL" --model "$MODEL" --run "$i" \
    --out "$RESULTS" --poll "$POLL" --signal "$signal" --target "$target" \
    --concurrency "${CONCURRENCY:-32}" || log "WARN: run $i timed out (kept in CSV as TIMEOUT)"
done
log "done. Results in $RESULTS/scale_runs.csv; summarise with: python3 summarize.py $RESULTS"
