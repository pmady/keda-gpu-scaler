# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Added

- **Per-workload scaling with `podSelector`** ([#142](https://github.com/pmady/keda-gpu-scaler/issues/142)). A trigger can now scale on only the GPUs its own pods hold, e.g. `podSelector: "app=vllm"`, scoped to the ScaledObject's namespace. Before this, every trigger saw every GPU on the node (or the cluster in split mode), so workloads sharing nodes scaled on each other's load. The DaemonSet reads which container holds each GPU from the kubelet PodResources API, and the scaler resolves the selector through the API server. Device IDs from the NVIDIA device plugin and GPU Operator (including time-slicing, MPS and MIG) and from GKE's built-in plugin (including time-sharing and MIG) are matched. On clusters with more than one GPU node, use split mode so the trigger sees every node's GPUs. Enable with `podAttribution.enabled=true` in the chart (`--pod-attribution`), which adds a read-only hostPath mount and a ClusterRole that can list pods.
- **Per-pod Prometheus metrics** `keda_gpu_scaler_pod_gpu_utilization_percent` and `keda_gpu_scaler_pod_gpu_memory_used_bytes`, labeled with `namespace`, `pod` and `container` when pod attribution is on. prometheus-adapter can serve them to a plain HorizontalPodAutoscaler, so per-workload GPU scaling also works on clusters without KEDA. See [Scaling without KEDA](docs/configuration.md#scaling-without-keda).
- `--metrics-refresh-interval` (default `15s`, Helm `metrics.refreshInterval`) refreshes the Prometheus GPU gauges in the background. They used to update only when KEDA polled, so without KEDA they stayed at their startup values.

## [v1.1.0] - 2026-11-30

### Added

- **Cross-node GPU aggregation** ([#113](https://github.com/pmady/keda-gpu-scaler/issues/113), [#259](https://github.com/pmady/keda-gpu-scaler/pull/259)). A new `--role` flag splits the scaler in two. `--role=agent` runs on every GPU node and serves that node's GPUs over an internal `NodeMetrics` gRPC service. `--role=aggregator` runs as a GPU-less Deployment, finds the agents through a headless Service, merges every GPU into one list and answers KEDA, so `avg`, `p95` and `p99` are computed over the whole fleet. An agent that misses `--agent-timeout` (default `2s`) drops out of that poll. If no agent answers, the last good result is served for `--agent-staleness` (default `30s`), after which the health check reports `NOT_SERVING`. `gpuIndex` is not available in this mode; use `gpu_uuid`. In Helm, set `aggregator.enabled=true` and point the ScaledObject at `<fullname>-aggregator`. The default `--role=combined` behaves as before. Contributed by @pingxin403.

### Changed

- The health check log messages no longer mention NVML, since in aggregator mode the check polls the agents.

### Fixed

- The docs said the binaries cannot start without the NVIDIA driver. `--mock-gpus` runs them on any host, and without it the startup error is `no supported GPU device found`. The getting started guide, FAQ and HPC page now say so ([#258](https://github.com/pmady/keda-gpu-scaler/pull/258)). Contributed by @pingxin403.
- `golang.org/x/net` is bumped to v0.63.0 for CVE-2026-78661.

### Dependencies

- `google.golang.org/grpc` 1.85.0, `nvidia/cuda` base image 13.5.0, and routine GitHub Actions and docs tooling updates.

## [v1.0.2] - 2026-10-12

Changes released across v0.6.0, v1.0.0, v1.0.1 and v1.0.2.

### Added

- **Synthetic GPU mode for clusters without hardware.** `--mock-gpus=N` (with `--mock-gpu-utilization`, default 50) makes the scaler serve N fixed synthetic devices instead of reading NVML, so the KEDA integration can be tried on kind, k3d or a lab cluster with no GPUs. Exposed in the Helm chart as `mock.enabled`, `mock.gpus` and `mock.utilization`; see "Try it without a GPU" in the getting started guide.
- **gRPC health check for the scaler server** ([#109](https://github.com/pmady/keda-gpu-scaler/issues/109)). The gRPC server now implements the [gRPC Health Checking Protocol](https://github.com/grpc/grpc/blob/master/doc/health-checking.md) (`google.golang.org/grpc/health`, `grpc_health_v1`). A new `pkg/healthcheck` background checker polls NVML (`DeviceCount()`) every `--health-check-interval` (default `30s`) and reports `SERVING` while NVML responds or `NOT_SERVING` on failure, replacing the previous always-`SERVING` status. The Helm chart's liveness/readiness probes now default to the native Kubernetes `grpc` probe type against this status (`probes.type: grpc`, requires Kubernetes 1.24+); set `probes.type: http` to keep the previous `/healthz`/`/readyz` HTTP probes on older clusters.
- **Flux shell plugin for automatic GPU metrics collection** ([#60](https://github.com/pmady/keda-gpu-scaler/issues/60)). `deploy/flux/gpu-monitor.lua` is a drop-in for flux-core's builtin `coprocess` shell plugin ([flux-framework/flux-core#7723](https://github.com/flux-framework/flux-core/pull/7723)) that starts `gpu-metrics` automatically alongside a job (`flux run -o gpu-monitor ...`) and stops it cleanly when the job's tasks complete, replacing the manual side-by-side `flux run` companion-process pattern. `runContinuous()` in `cmd/gpu-metrics` (the continuous-collection loop) is now covered by tests validating clean, prompt shutdown on SIGTERM with no leaked polling goroutine, matching how Flux terminates coprocesses.
- **`p95`/`p99` multi-GPU aggregation methods**. On nodes with several GPUs, a single hot GPU could dominate `max` and trigger unnecessary scaling. `aggregation: p95` / `aggregation: p99` reduce per-GPU values using the nearest-rank percentile method instead, so outliers can be ignored. ([#69](https://github.com/pmady/keda-gpu-scaler/issues/69))
- **MIG (Multi-Instance GPU) per-instance metrics**. `CollectAll()` auto-detects MIG-enabled GPUs and enumerates each compute instance via NVML, returning one `Metrics` entry per instance instead of one per physical GPU. Shared chip-level metrics (temperature, power, PCIe, NVLink) are read from the parent GPU and copied into every instance. In HPC environments (SLURM, Flux), MIG UUIDs in `CUDA_VISIBLE_DEVICES` are detected and resolved individually via `CollectByUUID()`. New `Metrics` fields: `IsMIGInstance`, `ParentIndex`, `MigProfile`. New CSV columns: `is_mig_instance`, `parent_index`, `mig_profile`. Table output shows `gpu<N>/inst<M>` labels for MIG rows.
- **vLLM queue depth and KV cache usage scaling** (`pkg/vllm`). Reads pending request count directly from the vLLM engine's Prometheus `/metrics` endpoint instead of relying on GPU utilization as a proxy, for faster scaling reaction time ([#28](https://github.com/pmady/keda-gpu-scaler/issues/28)). New `vllm_queue_depth` (`vllm:num_requests_waiting`) and `vllm_kv_cache_usage` (`vllm:gpu_cache_usage_perc`) metric types, a new `vllmEndpoint` trigger parameter, and a `vllm-queue-depth` pre-built profile. vLLM clients are cached per endpoint on the scaler.
- **`tgi-inference` pre-built profile** for HuggingFace Text Generation Inference (TGI) serving ([#64](https://github.com/pmady/keda-gpu-scaler/issues/64)). Memory-based (`memory_used_percent`, target 75, activation 5), with scale-to-zero support like `vllm-inference` and `ollama`. Example ScaledObject at `deploy/examples/tgi-scaledobject.yaml`.
- **Triton Inference Server queue-wait and request-rate scaling** (`pkg/triton`) ([#111](https://github.com/pmady/keda-gpu-scaler/issues/111)). Reads average inference queue wait time and request throughput directly from Triton's own Prometheus `/metrics` endpoint instead of relying on GPU utilization as a proxy. Since Triton reports `nv_inference_queue_duration_us` and `nv_inference_count` as cumulative counters, `pkg/triton` derives `triton_queue_wait_ms` and `triton_request_rate` by diffing two consecutive scrapes of the same endpoint (both report `0` until a second scrape is available). New `triton_queue_wait_ms` and `triton_request_rate` metric types, a new `tritonEndpoint` trigger parameter, and `triton-queue-wait` / `triton-request-rate` pre-built profiles. Triton clients are cached per endpoint on the scaler, mirroring the existing vLLM client cache.
- **Configurable scale-down cooldown** ([#110](https://github.com/pmady/keda-gpu-scaler/issues/110)). New `cooldownSeconds` trigger parameter (default `60`, `0` disables). After a scale-down, `GetMetrics` keeps reporting the previous, higher value for the duration of the window so the HPA has no reason to shrink again; scale-up is never delayed. State is keyed per metric series (ScaledObject plus trigger metadata), so multiple triggers on one ScaledObject don't share a baseline.

### Fixed

- `vllm_kv_cache_usage` always read 0 on vLLM's V1 engine, which exports the KV cache gauge as `vllm:kv_cache_usage_perc`; the scaler only looked for the old `vllm:gpu_cache_usage_perc`. Both names are accepted now. A scrape that succeeds but lacks the requested metric is also an error instead of a silent 0, so KEDA keeps the last value rather than scaling a busy server down. Reported by @qaisermehdi3-coder. ([#235](https://github.com/pmady/keda-gpu-scaler/issues/235))
- Helm chart and manifests pointed at image tags that were never published. The chart's `appVersion` was `0.1.0` and the release workflow stamped published charts with `X.Y.Z`, while the images job pushes `vX.Y.Z`, so a default install ended in `ImagePullBackOff` (`ghcr.io/pmady/keda-gpu-scaler:0.1.0: not found`). `appVersion` is now `v1.0.1`, the release workflow passes the git tag through as `appVersion`, and `deploy/manifests.yaml` references `v1.0.1`. ([#231](https://github.com/pmady/keda-gpu-scaler/discussions/231))
- Helm chart: `nodeSelector` values are now rendered as strings, so `--set nodeSelector.<label>=true` no longer fails with `cannot unmarshal bool into Go struct field PodSpec.spec.template.spec.nodeSelector`. The install examples in the README, getting started guide and migration guide dropped the redundant `--set nodeSelector` flag (the label is the chart default) and now describe the no-GPU-Operator path (`runtimeClassName=""`, `nvmlHostMounts.enabled=true`). ([#231](https://github.com/pmady/keda-gpu-scaler/discussions/231))
- `parseMetadata` now rejects `gpuIndex` values less than `-1` with a clear error (`invalid gpuIndex -2: it must be -1 (all GPUs) or >= 0`) instead of silently accepting any negative integer. ([#128](https://github.com/pmady/keda-gpu-scaler/issues/128))

## [v0.5.0] - 2026-06-23

### Added

- **Cross-environment GPU metrics parity** (`--env` flag): Single binary and unified JSON schema across Kubernetes, SLURM, Flux, and standalone. The `pkg/env` package auto-detects the orchestrator (priority: SLURM → Flux → Kubernetes → standalone) and populates a common `environment` block in all output formats (JSON, CSV, table). Replaces the separate `--slurm` and `--flux` flags.
- Unified JSON output schema with top-level `environment` and `collected_at` fields for cross-environment GPU comparison.
- `pkg/env` package: `Detect()`, `Parse()`, `FromType()`, `Context` with `VisibleDevices()`, `Header()`, `Row()`.
- Kubernetes environment detection via `KUBERNETES_SERVICE_HOST`; pod/node/namespace metadata via Downward API env vars.
- Runtime environment metadata logged at startup (orchestrator, node, pod, namespace).
- `docs/cross-env-comparison.md`: Guide for comparing GPU performance across on-prem and cloud.
- CI: arm64 builds, release checksums, semver tag guard rail.

### Changed

- Bumped `github.com/NVIDIA/go-nvml` to 0.13.2-0.

### Contributors

- [@venkata22a](https://github.com/venkata22a) - Cross-environment metrics, Flux integration, CI/CD improvements

[v0.5.0]: https://github.com/pmady/keda-gpu-scaler/compare/v0.4.0...v0.5.0

## [v0.4.0] - 2026-06-08

### Added

- HTTP health probes (`--probe-port=8081`) with `/healthz` and `/readyz` endpoints
- PCIe bandwidth metrics: `pcie_tx_kbps`, `pcie_rx_kbps` for CPU↔GPU throughput monitoring
- NVLink bandwidth metrics: `nvlink_tx_mbps`, `nvlink_rx_mbps` for GPU↔GPU communication monitoring
- `distributed-training` scaling profile optimized for NVLink systems
- Standalone `gpu-metrics` CLI for HPC environments (SLURM, Flux, bare metal)
- SLURM workload manager integration for gpu-metrics CLI
- Updated Prometheus metrics with PCIe/NVLink throughput gauges and device count
- Support for 10 total metric types including temperature, power draw, and memory metrics
- Graceful handling of non-NVLink hardware (metrics return 0 with debug logging)

### Changed

- Updated metricType parameter documentation with complete supported values table
- Enhanced scaling profiles table from 4 to 5 profiles
- Improved test coverage with dedicated PCIe/NVLink test functions

### Contributors

- [@ibobgunardi](https://github.com/ibobgunardi) - HTTP health probes implementation
- [@venkata22a](https://github.com/venkata22a) - PCIe/NVLink bandwidth metrics, CI/CD, and comprehensive documentation

[v0.4.0]: https://github.com/pmady/keda-gpu-scaler/compare/v0.3.0...v0.4.0

## [v0.3.0] - 2026-05-29

### Added

- Optional Prometheus metrics endpoint (`--metrics-port=9090`, set to 0 to disable)
- Per-GPU Prometheus gauges: utilization, memory, temperature, power draw
- Scaler operational metrics: collection counters, duration histogram, gRPC request counters
- `InstrumentedCollector` wrapper for transparent metrics collection
- `/healthz` HTTP health check endpoint (when metrics enabled)
- Helm values: `metrics.enabled` and `metrics.port`
- Unit tests for `pkg/metrics` package

## [v0.2.0] - 2026-05-25

### Added

- GPU collector package tests (`pkg/gpu/collector_test.go`) — MockCollector interface compliance, boundary conditions, empty device handling

### Changed

- Dependabot updates: grpc 1.81.1, zap 1.28.0, golangci-lint-action v9, actions/checkout v6, actions/setup-go v6, docker/login-action v4, docker/build-push-action v7

[v0.2.0]: https://github.com/pmady/keda-gpu-scaler/compare/v0.1.0...v0.2.0

## [v0.1.0] - 2026-05-19

### Added

- KEDA External Scaler gRPC server implementing `externalscaler.ExternalScalerServer`
- Direct NVML GPU metrics collection via `go-nvml` C-bindings
- 6 GPU metrics: utilization, memory utilization, memory used (MiB and %), temperature, power draw
- Pre-built scaling profiles: `vllm-inference`, `triton-inference`, `training`, `batch`
- Multi-GPU aggregation: `max`, `min`, `avg`, `sum`
- Scale-to-zero support via KEDA activation thresholds
- Per-GPU index targeting (`gpuIndex` parameter)
- Mock GPU collector for development and testing without hardware
- DaemonSet deployment manifests and Helm chart
- Unit tests for profiles, metric aggregation, and gRPC server
- E2E tests for full gRPC scaling path (no GPU required)
- CI pipeline: build, unit tests, e2e tests, lint, Helm lint, Docker build + push
- OpenSSF Best Practices badge

[v0.1.0]: https://github.com/pmady/keda-gpu-scaler/releases/tag/v0.1.0
