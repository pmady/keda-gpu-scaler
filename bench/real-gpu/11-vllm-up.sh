#!/usr/bin/env bash
# 11-vllm-up.sh [MODEL]: deploy one vLLM replica on a GPU time-slice, then
# restart it COLD_STARTS times to measure the start-up path a scale-out pays:
# create -> scheduled -> container started -> Ready (model load + engine init).
# The first start downloads the model into /var/lib/bench-hf and is reported
# separately. About 10 minutes per model. Output: coldstart.csv
source "$(dirname "$0")/lib.sh"
MODEL="${1:-${MODEL:-Qwen/Qwen2.5-0.5B-Instruct}}"
VLLM_IMAGE="${VLLM_IMAGE:-docker.io/vllm/vllm-openai:latest}"
GPU_MEM_UTIL="${GPU_MEM_UTIL:-0.25}"
# --max-num-seqs caps concurrent sequences so extra requests queue
# deterministically; that makes vllm:num_requests_waiting a clean load signal.
VLLM_EXTRA_ARGS="${VLLM_EXTRA_ARGS:---enforce-eager --max-num-seqs 8 --max-model-len 2048}"
COLD_STARTS="${COLD_STARTS:-3}"

cc="$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader | head -1)"
dtype=auto; awk "BEGIN{exit !($cc < 8.0)}" && dtype=half   # no bf16 before Ampere
log "model=$MODEL compute_cap=$cc dtype=$dtype gpu_mem_util=$GPU_MEM_UTIL"

kubectl create ns bench --dry-run=client -o yaml | kubectl apply -f - >/dev/null
args="\"--model\", \"$MODEL\", \"--port\", \"8000\", \"--dtype\", \"$dtype\", \"--gpu-memory-utilization\", \"$GPU_MEM_UTIL\""
for a in $VLLM_EXTRA_ARGS; do args="$args, \"$a\""; done

kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: vllm, namespace: bench, labels: {app: vllm}}
spec:
  replicas: 1
  selector: {matchLabels: {app: vllm}}
  template:
    metadata:
      labels: {app: vllm}
      annotations: {prometheus.io/scrape: "true", prometheus.io/port: "8000", prometheus.io/path: /metrics}
    spec:
      # The Service is named "vllm", so Kubernetes would inject VLLM_PORT=tcp://...
      # and friends; vLLM reads VLLM_PORT as its own integer setting and the
      # engine core dies in enable_envs_cache(). Keep service links off.
      enableServiceLinks: false
      runtimeClassName: nvidia
      terminationGracePeriodSeconds: 5
      containers:
      - name: vllm
        image: $VLLM_IMAGE
        imagePullPolicy: IfNotPresent
        args: [$args]
        env:
        - {name: HF_HOME, value: /hf}
        ports: [{containerPort: 8000, name: http}]
        resources: {limits: {nvidia.com/gpu: 1}}
        readinessProbe: {httpGet: {path: /health, port: 8000}, periodSeconds: 1, failureThreshold: 1200}
        volumeMounts: [{name: hf, mountPath: /hf}, {name: shm, mountPath: /dev/shm}]
      volumes:
      - {name: hf, hostPath: {path: /var/lib/bench-hf, type: DirectoryOrCreate}}
      - {name: shm, emptyDir: {medium: Memory, sizeLimit: 2Gi}}
---
apiVersion: v1
kind: Service
metadata: {name: vllm, namespace: bench}
spec:
  selector: {app: vllm}
  ports: [{port: 8000, targetPort: 8000, name: http}]
EOF

csv="$RESULTS/coldstart.csv"
[ -f "$csv" ] || echo "model,attempt,kind,scheduled_s,container_started_s,ready_s,model_load_s" > "$csv"
kubectl -n bench rollout status deploy/vllm --timeout=30m
python3 "$BENCH_DIR/scalewatch.py" pod-phases --ns bench --selector app=vllm \
  --model "$MODEL" --attempt 0 --kind first-start-with-download >> "$csv"

for i in $(seq 1 "$COLD_STARTS"); do
  log "warm-cache cold start $i/$COLD_STARTS"
  kubectl -n bench delete pod -l app=vllm --wait=true >/dev/null
  sleep 2
  kubectl -n bench wait --for=condition=Ready pod -l app=vllm --timeout=20m >/dev/null
  python3 "$BENCH_DIR/scalewatch.py" pod-phases --ns bench --selector app=vllm \
    --model "$MODEL" --attempt "$i" --kind cached-model >> "$csv"
done
column -s, -t < "$csv"
log "vLLM is up. Next: ./12-scale-run.sh <mode>"
