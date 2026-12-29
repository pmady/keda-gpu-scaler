#!/usr/bin/env python3
"""Timeline recorder for scale-out runs. Standard library only; shells out to kubectl.

  scalewatch.py pod-phases --ns bench --selector app=vllm --model M --attempt N --kind K
      Print one CSV row with the newest pod's start-up phases (seconds from creation).

  scalewatch.py run --ns bench --mode MODE --model M --run N --out DIR
      Start load against the vLLM Service, sample every 0.5 s, and record when
      (a) the waiting queue first reaches --target, (b) the HPA/deployment asks for
      a second replica, (c) that replica is created, scheduled, started and Ready.
      Then stop load and time the scale-in back to one replica.
      Appends a row to DIR/scale_runs.csv and writes DIR/timeseries/<mode>-<model>-<run>.csv.
"""
import argparse
import csv
import datetime as dt
import json
import os
import subprocess
import sys
import threading
import time
import urllib.request


def kubectl_json(*args):
    out = subprocess.run(["kubectl", *args, "-o", "json"], check=True, capture_output=True, text=True).stdout
    return json.loads(out)


def ts(s):
    return dt.datetime.strptime(s, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=dt.timezone.utc).timestamp() if s else None


def phases(pod):
    created = ts(pod["metadata"]["creationTimestamp"])
    cond = {c["type"]: ts(c.get("lastTransitionTime")) for c in pod["status"].get("conditions", [])
            if c.get("status") == "True"}
    started = None
    for c in pod["status"].get("containerStatuses", []):
        started = ts(c.get("state", {}).get("running", {}).get("startedAt"))
    return created, cond.get("PodScheduled"), started, cond.get("Ready")


def rel(t, base):
    return "" if t is None or base is None else f"{t - base:.1f}"


def cmd_pod_phases(a):
    pods = kubectl_json("-n", a.ns, "get", "pods", "-l", a.selector)["items"]
    pod = max(pods, key=lambda p: p["metadata"]["creationTimestamp"])
    c, s, st, r = phases(pod)
    load = "" if st is None or r is None else f"{r - st:.1f}"
    print(",".join([a.model, str(a.attempt), a.kind, rel(s, c), rel(st, c), rel(r, c), load]))


def vllm_waiting(url):
    try:
        with urllib.request.urlopen(url, timeout=2) as r:
            for line in r.read().decode().splitlines():
                if line.startswith("vllm:num_requests_waiting"):
                    return float(line.rsplit(" ", 1)[1])
    except Exception:
        return None
    return None


def gpu_util():
    try:
        out = subprocess.run(["nvidia-smi", "--query-gpu=utilization.gpu", "--format=csv,noheader,nounits"],
                             capture_output=True, text=True, timeout=5).stdout
        return float(out.split()[0])
    except Exception:
        return None


class Load:
    """Closed-loop load: `concurrency` workers each send one completion at a time."""

    def __init__(self, base, model, concurrency, max_tokens):
        self.base, self.model, self.n, self.max_tokens = base, model, concurrency, max_tokens
        self.stop = threading.Event()
        self.ok = self.err = 0
        self.lock = threading.Lock()

    def worker(self):
        body = json.dumps({"model": self.model, "prompt": "Explain how Kubernetes schedules GPU workloads.",
                           "max_tokens": self.max_tokens, "temperature": 0.7}).encode()
        while not self.stop.is_set():
            try:
                req = urllib.request.Request(self.base + "/v1/completions", body, {"Content-Type": "application/json"})
                urllib.request.urlopen(req, timeout=300).read()
                with self.lock:
                    self.ok += 1
            except Exception:
                with self.lock:
                    self.err += 1
                time.sleep(0.2)

    def start(self):
        self.threads = [threading.Thread(target=self.worker, daemon=True) for _ in range(self.n)]
        for t in self.threads:
            t.start()


def cmd_run(a):
    svc = kubectl_json("-n", a.ns, "get", "svc", "vllm")
    base = f"http://{svc['spec']['clusterIP']}:8000"
    metrics_url = base + "/metrics"
    os.makedirs(os.path.join(a.out, "timeseries"), exist_ok=True)
    tag = f"{a.mode}-{a.model.split('/')[-1]}-{a.run}"
    series = open(os.path.join(a.out, "timeseries", tag + ".csv"), "w", newline="")
    sw = csv.writer(series)
    sw.writerow(["t", "phase", "queue_waiting", "gpu_util", "hpa_metric", "spec_replicas", "ready_replicas"])

    load = Load(base, a.model, a.concurrency, a.max_tokens)
    t0 = time.time()
    load.start()
    ev = {"metric_cross": None, "scale_decision": None}
    new_pod = None
    deadline = t0 + a.timeout

    def sample(phase):
        q = vllm_waiting(metrics_url)
        u = gpu_util()
        d = kubectl_json("-n", a.ns, "get", "deploy", "vllm")
        hpa_val = ""
        try:
            h = kubectl_json("-n", a.ns, "get", "hpa")["items"]
            m = h[0]["status"].get("currentMetrics") or []
            ext = m[0].get("external", {}).get("current", {}) if m else {}
            hpa_val = ext.get("averageValue") or ext.get("value") or ""
        except Exception:
            pass
        spec, ready = d["spec"].get("replicas", 0), d["status"].get("readyReplicas", 0)
        sw.writerow([f"{time.time() - t0:.2f}", phase, "" if q is None else q, "" if u is None else u,
                     hpa_val, spec, ready])
        return (u if a.signal == "util" else q), spec, ready

    # ---- scale-out ----
    while time.time() < deadline:
        q, spec, ready = sample("load")
        now = time.time()
        if ev["metric_cross"] is None and q is not None and q >= a.target:
            ev["metric_cross"] = now
        if ev["scale_decision"] is None and spec > 1:
            ev["scale_decision"] = now
        if ready > 1:
            break
        time.sleep(0.5)
    pods = kubectl_json("-n", a.ns, "get", "pods", "-l", "app=vllm")["items"]
    fresh = [p for p in pods if ts(p["metadata"]["creationTimestamp"]) >= int(t0)]
    if fresh:
        new_pod = phases(min(fresh, key=lambda p: p["metadata"]["creationTimestamp"]))

    # ---- scale-in ----
    load.stop.set()
    t_stop = time.time()
    t_back = None
    while time.time() < t_stop + a.scale_in_timeout:
        _, spec, _ = sample("drain")
        if spec <= 1:
            t_back = time.time()
            break
        time.sleep(1)
    series.close()

    c, s, st, r = new_pod or (None, None, None, None)
    row = {
        "mode": a.mode, "model": a.model, "run": a.run, "poll_s": a.poll, "signal": a.signal, "target": a.target,
        "concurrency": a.concurrency,
        "metric_cross_s": rel(ev["metric_cross"], t0),
        "scale_decision_s": rel(ev["scale_decision"], t0),
        "pod_created_s": rel(c, t0), "pod_scheduled_s": rel(s, t0),
        "container_started_s": rel(st, t0), "pod_ready_s": rel(r, t0),
        "decision_after_cross_s": rel(ev["scale_decision"], ev["metric_cross"]),
        "model_load_s": rel(r, st),
        "scale_in_s": rel(t_back, t_stop),
        "requests_ok": load.ok, "requests_err": load.err,
        "completed": "yes" if r else "TIMEOUT",
    }
    path = os.path.join(a.out, "scale_runs.csv")
    new = not os.path.exists(path)
    with open(path, "a", newline="") as f:
        w = csv.DictWriter(f, fieldnames=list(row))
        if new:
            w.writeheader()
        w.writerow(row)
    print(json.dumps(row, indent=1))
    if not r:
        sys.exit(2)


def main():
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("pod-phases")
    p.add_argument("--ns", required=True)
    p.add_argument("--selector", required=True)
    p.add_argument("--model", required=True)
    p.add_argument("--attempt", required=True)
    p.add_argument("--kind", required=True)
    r = sub.add_parser("run")
    r.add_argument("--ns", default="bench")
    r.add_argument("--mode", required=True)
    r.add_argument("--model", required=True)
    r.add_argument("--run", type=int, required=True)
    r.add_argument("--out", required=True)
    r.add_argument("--poll", type=int, default=5)
    r.add_argument("--target", type=float, default=5, help="threshold the trigger uses (queue length or util %%)")
    r.add_argument("--signal", choices=["queue", "util"], default="queue")
    r.add_argument("--concurrency", type=int, default=32)
    r.add_argument("--max-tokens", type=int, default=256)
    r.add_argument("--timeout", type=int, default=600)
    r.add_argument("--scale-in-timeout", type=int, default=300)
    a = ap.parse_args()
    {"pod-phases": cmd_pod_phases, "run": cmd_run}[a.cmd](a)


if __name__ == "__main__":
    main()
