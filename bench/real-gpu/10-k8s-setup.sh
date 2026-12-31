#!/usr/bin/env bash
# 10-k8s-setup.sh: prepare the single-node k3s GPU cluster for scaling runs.
# Idempotent; safe to re-run. About 15-25 minutes, most of it image pulls.
#
#  1. kubectl access, RuntimeClass "nvidia", GPU node label
#  2. NVIDIA time-slicing so one physical GPU shows as TS_REPLICAS schedulable
#     GPUs (otherwise a second vLLM replica can never schedule)
#  3. KEDA, keda-gpu-scaler (from this checkout's chart)
#  4. Baseline pipeline: Prometheus + dcgm-exporter
#  5. Pre-pull the vLLM image and time the pull (a cold-start component on its own)
source "$(dirname "$0")/lib.sh"
TS_REPLICAS="${TS_REPLICAS:-4}"
PROM_SCRAPE="${PROM_SCRAPE:-15s}"
VLLM_IMAGE="${VLLM_IMAGE:-docker.io/vllm/vllm-openai:latest}"

# ---- 1. cluster access -------------------------------------------------------
# A plain GPU server (driver + NVIDIA container toolkit, no Kubernetes) gets a
# single-node k3s here. k3s finds the NVIDIA runtime on start and registers
# the "nvidia" containerd handler that the RuntimeClass below points at.
if ! command -v k3s >/dev/null 2>&1 && ! kubectl get nodes >/dev/null 2>&1; then
  log "no Kubernetes found: installing single-node k3s"
  curl -sfL https://get.k3s.io | sudo INSTALL_K3S_EXEC="--write-kubeconfig-mode 644" sh -
  for _ in $(seq 1 60); do sudo k3s kubectl get nodes 2>/dev/null | grep -q ' Ready' && break; sleep 5; done
  sudo grep -rqs 'nvidia' /var/lib/rancher/k3s/agent/etc/containerd/ \
    || die "k3s did not register the NVIDIA runtime; is nvidia-container-toolkit installed?"
  k3s --version | head -1 > "$RESULTS/k3s_version.txt"
fi
# helm (unlike the k3s kubectl symlink) only reads ~/.kube/config, so always
# write it from the k3s kubeconfig when it is missing.
if [ ! -s ~/.kube/config ] && sudo test -r /etc/rancher/k3s/k3s.yaml; then
  mkdir -p ~/.kube && sudo cat /etc/rancher/k3s/k3s.yaml > ~/.kube/config && chmod 600 ~/.kube/config
fi
export KUBECONFIG=~/.kube/config
kubectl get nodes -o wide
NODE="$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')"

if ! command -v helm >/dev/null 2>&1; then
  log "installing helm"
  curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash
fi

kubectl get runtimeclass nvidia >/dev/null 2>&1 || kubectl apply -f - <<'EOF'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata: {name: nvidia}
handler: nvidia
EOF
kubectl label node "$NODE" nvidia.com/gpu.present=true --overwrite >/dev/null

drv_cuda="$(nvidia-smi | grep -oE 'CUDA Version: [0-9.]+' | awk '{print $3}')"
log "driver supports CUDA up to $drv_cuda"

# ---- 2. time-slicing ---------------------------------------------------------
cat > "$RESULTS/time-slicing.yaml" <<EOF
version: v1
sharing:
  timeSlicing:
    resources:
    - name: nvidia.com/gpu
      replicas: $TS_REPLICAS
EOF
gpus() { kubectl get node "$NODE" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}'; }
log "allocatable nvidia.com/gpu before: $(gpus)"

if [ "$(gpus)" != "$TS_REPLICAS" ]; then
  if kubectl get clusterpolicies.nvidia.com >/dev/null 2>&1; then
    log "GPU Operator found: enabling time-slicing through the ClusterPolicy"
    ns="$(kubectl get pods -A -l app=nvidia-device-plugin-daemonset -o jsonpath='{.items[0].metadata.namespace}' 2>/dev/null || echo gpu-operator)"
    kubectl -n "$ns" create configmap time-slicing-config --from-file=any="$RESULTS/time-slicing.yaml" \
      --dry-run=client -o yaml | kubectl apply -f -
    kubectl patch clusterpolicies.nvidia.com/cluster-policy --type merge \
      -p '{"spec":{"devicePlugin":{"config":{"name":"time-slicing-config","default":"any"}}}}'
  else
    existing="$(kubectl get ds -A --no-headers 2>/dev/null | awk '/nvidia-device-plugin/{print $1"/"$2}' | head -1)"
    if [ -n "$existing" ] && ! helm list -A 2>/dev/null | grep -q '^nvdp'; then
      [ "${FORCE_REPLACE_PLUGIN:-0}" = 1 ] || die "device plugin $existing was not installed by this script. Re-run with FORCE_REPLACE_PLUGIN=1 to replace it with the Helm chart configured for time-slicing (fine on a throwaway sandbox)."
      kubectl -n "${existing%/*}" delete ds "${existing#*/}"
    fi
    log "installing NVIDIA device plugin with time-slicing"
    helm repo add nvdp https://nvidia.github.io/k8s-device-plugin >/dev/null 2>&1 || true
    helm repo update nvdp >/dev/null
    helm upgrade -i nvdp nvdp/nvidia-device-plugin -n nvidia-device-plugin --create-namespace \
      --set runtimeClassName=nvidia --set config.default=config \
      --set-file config.map.config="$RESULTS/time-slicing.yaml" --wait
  fi
  for _ in $(seq 60); do [ "$(gpus)" = "$TS_REPLICAS" ] && break; sleep 5; done
fi
[ "$(gpus)" = "$TS_REPLICAS" ] || die "allocatable nvidia.com/gpu is '$(gpus)', expected $TS_REPLICAS"
log "allocatable nvidia.com/gpu: $(gpus) (time-sliced)"

# ---- 3. KEDA + keda-gpu-scaler -----------------------------------------------
helm repo add kedacore https://kedacore.github.io/charts >/dev/null 2>&1 || true
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null 2>&1 || true
helm repo add dcgm https://nvidia.github.io/dcgm-exporter/helm-charts >/dev/null 2>&1 || true
helm repo update >/dev/null
helm upgrade -i keda kedacore/keda -n keda --create-namespace --wait

helm upgrade -i keda-gpu-scaler "$REPO_ROOT/deploy/helm/keda-gpu-scaler" -n keda \
  --set fullnameOverride=keda-gpu-scaler --set logLevel=debug
# The image is built on nvidia/cuda:13.x, whose NVIDIA_REQUIRE_CUDA makes the
# runtime refuse older drivers even though the scaler only uses NVML.
kubectl -n keda set env ds/keda-gpu-scaler NVIDIA_DISABLE_REQUIRE=true >/dev/null
kubectl -n keda rollout status ds/keda-gpu-scaler --timeout=5m

# ---- 4. baseline: Prometheus + dcgm-exporter ---------------------------------
helm upgrade -i prometheus prometheus-community/prometheus -n monitoring --create-namespace \
  --set alertmanager.enabled=false --set prometheus-pushgateway.enabled=false \
  --set prometheus-node-exporter.enabled=false --set kube-state-metrics.enabled=false \
  --set server.persistentVolume.enabled=false \
  --set server.global.scrape_interval="$PROM_SCRAPE" --set server.global.evaluation_interval="$PROM_SCRAPE" \
  --wait
if ! kubectl get ds -A --no-headers | grep -q dcgm-exporter; then
  helm upgrade -i dcgm-exporter dcgm/dcgm-exporter -n monitoring \
    --set serviceMonitor.enabled=false
  kubectl -n monitoring patch ds dcgm-exporter --type merge \
    -p '{"spec":{"template":{"spec":{"runtimeClassName":"nvidia"}}}}'
  kubectl -n monitoring set env ds/dcgm-exporter NVIDIA_DISABLE_REQUIRE=true >/dev/null
fi
dcgm_ns="$(kubectl get svc -A --no-headers | awk '/dcgm-exporter/{print $1; exit}')"
dcgm_svc="$(kubectl get svc -A --no-headers | awk '/dcgm-exporter/{print $2; exit}')"
kubectl -n "$dcgm_ns" annotate svc "$dcgm_svc" prometheus.io/scrape=true prometheus.io/port=9400 --overwrite >/dev/null
kubectl -n "$dcgm_ns" rollout status ds/"$dcgm_svc" --timeout=5m || log "WARN: check dcgm-exporter pods"

# ---- 5. vLLM image pre-pull (timed) ------------------------------------------
log "pre-pulling $VLLM_IMAGE (timed; this is several GB)"
t0=$(now); sudo k3s crictl pull "$VLLM_IMAGE" >/dev/null; t1=$(now)
echo "image,pull_seconds" > "$RESULTS/image_pull.csv"
echo "$VLLM_IMAGE,$(awk "BEGIN{print $t1 - $t0}")" >> "$RESULTS/image_pull.csv"
# Record the digest: ":latest" moves, the digest is what the paper cites.
sudo k3s crictl inspecti -o json "$VLLM_IMAGE" | python3 -c \
  'import json,sys; s=json.load(sys.stdin)["status"]; print("digest:", s["repoDigests"]); print("size_bytes:", s["size"])' \
  > "$RESULTS/vllm_image.txt" || true
sudo mkdir -p /var/lib/bench-hf && sudo chmod 777 /var/lib/bench-hf

{ helm list -A; echo; kubectl get pods -A -o wide; } > "$RESULTS/cluster-state.txt"
helm list -A
log "setup done. Next: ./11-vllm-up.sh"
