# KEDA GPU Scaler

A [KEDA](https://keda.sh) external scaler that autoscales Kubernetes GPU
workloads on real hardware metrics. A DaemonSet on each GPU node reads
utilization, memory, temperature, power and PCIe/NVLink throughput directly
from NVIDIA NVML and serves them to KEDA over the external scaler gRPC
interface. No DCGM exporter, Prometheus server or PromQL adapter sits in the
metric path, so metric age is KEDA's `pollingInterval` plus one NVML read.

## Why a DaemonSet

NVML only sees GPUs on the node where it runs, so the scaler runs on every GPU
node. The KEDA operator never touches NVML; it calls the scaler's ClusterIP
Service like any other external scaler. An optional agent/aggregator mode
merges metrics from every node for cluster-wide scaling.

## Features

- Scaling profiles for inference engines: `vllm-inference`,
  `vllm-queue-depth` (reads the vLLM engine's own queue and KV-cache metrics),
  `triton-inference`, `distributed-training` and more
- Per-GPU or aggregated metrics (`max`, `min`, `avg`, `sum`, `p95`, `p99`)
- MIG instance support
- Scale-to-zero with an activation threshold
- Optional Prometheus metrics endpoint for observability
- Mock GPU mode for trying it on clusters without GPU hardware

## Example

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: vllm-inference-scaler
spec:
  scaleTargetRef:
    name: vllm-deployment
  minReplicaCount: 1
  maxReplicaCount: 10
  triggers:
    - type: external
      metadata:
        scalerAddress: keda-gpu-scaler.keda.svc.cluster.local:6000
        profile: vllm-inference
```

Documentation, examples and the full list of profiles and metadata fields:
https://github.com/pmady/keda-gpu-scaler
