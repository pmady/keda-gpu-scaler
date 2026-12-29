# Real-GPU benchmark kit

Measures keda-gpu-scaler and gpu-mcp-server on one NVIDIA GPU, replacing the
estimates in [BENCHMARKS.md](../../BENCHMARKS.md) and filling the "planned
benchmark" gap in the evaluation section of the arXiv preprint
([paper/arxiv/main.tex](../../paper/arxiv/main.tex)).

Target machine: a single-node k3s cluster with one NVIDIA GPU, the NVIDIA
driver and container toolkit installed (for example a 16 GB GPU, 4 vCPU,
16 GB RAM sandbox). Nothing here needs a cloud account or credentials.

## What it measures

| Step | Script | Output | Answers |
|------|--------|--------|---------|
| Environment | `00-env.sh` | `env/` | Which GPU, driver, CUDA, kernel, commits |
| NVML call cost | `01-nvml.sh` | `nvml_latency.csv` | p50/p99 of every NVML call the scaler makes, and of a full device read |
| What KEDA sees | `02-grpc.sh` | `grpc_latency.csv`, `scaler_memory.csv` | `GetMetrics` latency (sequential, 8 concurrent) with a live NVML read; process RSS |
| gpu-mcp-server | `03-mcp-and-cli.sh` | `mcp/` | MCP tool-call latency vs shelling out to `nvidia-smi`; one real response per tool; real `gpu-metrics` CLI output |
| Cluster setup | `10-k8s-setup.sh` | `cluster-state.txt`, `image_pull.csv` | Time-slicing, KEDA, scaler, Prometheus + dcgm-exporter baseline; image pull time |
| Replica start-up | `11-vllm-up.sh` | `coldstart.csv` | Pod create, schedule, container start, Ready (model load) |
| Scale-out | `12-scale-run.sh MODE` | `scale_runs.csv`, `timeseries/` | Time from a load spike to a scale decision and to a Ready second replica, per trigger path |
| Tables | `summarize.py DIR` | `summary.md`, `summary.tex` | Median and [min, max] over runs |

Scale-out modes compare the same signal through two paths, with the same KEDA
`pollingInterval` and HPA behaviour:

- `kgs-queue` vs `prom-queue`: vLLM waiting-queue length, read by the scaler at
  poll time vs scraped by Prometheus and queried by KEDA's Prometheus trigger.
- `kgs-util` vs `dcgm-util`: GPU utilization from NVML at poll time vs
  dcgm-exporter scraped by Prometheus.
- `prom-queue-5s` (phase `fair`): the Prometheus path again with a 5 s scrape,
  so the comparison does not rest on a slow default.

## Running it

```bash
git clone https://github.com/pmady/keda-gpu-scaler.git && cd keda-gpu-scaler/bench/real-gpu
tmux new -s bench          # keeps runs alive if the browser tab drops
./run-all.sh host          # ~30 min
./run-all.sh k8s           # ~3 h
./run-all.sh model2        # ~1.5 h
./run-all.sh fair          # ~40 min
./run-all.sh loaded        # ~15 min
python3 summarize.py ../../bench-results/*/
```

Results land in `bench-results/<host>-<date>/`. Copy the whole folder off the
machine before it is deleted (`scp -r` or `tar czf` and download).

Tunables (environment variables): `RUNS` (5), `POLL` (5 s), `QUEUE_TARGET` (5),
`UTIL_TARGET` (60), `CONCURRENCY` (32), `MAX_REPLICAS` (2), `TS_REPLICAS` (4),
`PROM_SCRAPE` (15s), `VLLM_IMAGE`, `GPU_MEM_UTIL` (0.25), `VLLM_EXTRA_ARGS`.

## Reporting rules

- Every table states the GPU model, driver and the commit measured (`env/`).
- Report every run, including `TIMEOUT` rows; summaries are median and
  [min, max], never the best run.
- Replicas share one physical GPU through time-slicing. A new replica loads
  its model while the first one is busy, so model-load times include that
  contention. Say so wherever the numbers appear.
- The Prometheus baseline is reported at both 15 s and 5 s scrape intervals.
- `vllm/vllm-openai:latest` moves; cite the digest recorded in `vllm_image.txt`.

## Known issues these scripts work around

- The scaler image is built on `nvidia/cuda:13.x-base`, whose
  `NVIDIA_REQUIRE_CUDA` makes the NVIDIA runtime refuse drivers older than
  that CUDA version, although the scaler only needs NVML. `10-k8s-setup.sh`
  sets `NVIDIA_DISABLE_REQUIRE=true` on the DaemonSet. The Helm chart has no
  `extraEnv` value to do this declaratively.
- On GPUs before Ampere (compute capability < 8.0) vLLM needs `--dtype half`;
  `11-vllm-up.sh` picks it automatically.
