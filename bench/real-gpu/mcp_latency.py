#!/usr/bin/env python3
"""Time gpu-mcp-server tool calls over MCP streamable HTTP, and compare with
shelling out to nvidia-smi (what an agent does without the server).

Standard library only. Usage:
  mcp_latency.py --url http://127.0.0.1:8090/ --out DIR [--n 500] [--no-smi]
"""
import argparse
import csv
import json
import math
import os
import shutil
import subprocess
import time
import urllib.request

PROTOCOL = "2025-06-18"


class MCP:
    def __init__(self, url):
        self.url, self.session, self.next_id = url, None, 0

    def _post(self, payload):
        headers = {"Content-Type": "application/json",
                   "Accept": "application/json, text/event-stream",
                   "MCP-Protocol-Version": PROTOCOL}
        if self.session:
            headers["Mcp-Session-Id"] = self.session
        req = urllib.request.Request(self.url, json.dumps(payload).encode(), headers)
        with urllib.request.urlopen(req, timeout=30) as resp:
            self.session = resp.headers.get("Mcp-Session-Id", self.session)
            body = resp.read().decode()
            if not body.strip():
                return None
            if "text/event-stream" in resp.headers.get("Content-Type", ""):
                data = [l[5:].strip() for l in body.splitlines() if l.startswith("data:")]
                body = data[-1] if data else "{}"
            return json.loads(body)

    def request(self, method, params=None):
        self.next_id += 1
        msg = self._post({"jsonrpc": "2.0", "id": self.next_id, "method": method, "params": params or {}})
        if msg is None or "error" in msg:
            raise RuntimeError(f"{method}: {msg}")
        return msg["result"]

    def initialize(self):
        self.request("initialize", {"protocolVersion": PROTOCOL, "capabilities": {},
                                    "clientInfo": {"name": "keda-gpu-scaler-bench", "version": "0"}})
        self._post({"jsonrpc": "2.0", "method": "notifications/initialized"})


def stats(name, d):
    d = sorted(d)
    pct = lambda p: d[max(0, math.ceil(p / 100 * len(d)) - 1)]
    ms = lambda s: f"{s * 1000:.3f}"
    return [name, len(d), ms(pct(50)), ms(pct(90)), ms(pct(99)), ms(sum(d) / len(d)), ms(d[-1])]


def timed(fn, n, warmup=10):
    for _ in range(warmup):
        fn()
    out = []
    for _ in range(n):
        t = time.perf_counter()
        fn()
        out.append(time.perf_counter() - t)
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default="http://127.0.0.1:8090/")
    ap.add_argument("--out", default=".")
    ap.add_argument("--n", type=int, default=500)
    ap.add_argument("--no-smi", action="store_true")
    a = ap.parse_args()

    c = MCP(a.url)
    c.initialize()
    tools = [t["name"] for t in c.request("tools/list")["tools"]]
    print("tools:", tools)
    rows, samples = [], {}
    for tool in tools:
        args = {"index": 0} if tool == "get_gpu_metrics" else {}
        samples[tool] = c.request("tools/call", {"name": tool, "arguments": args})

        def call(tool=tool, args=args):
            r = c.request("tools/call", {"name": tool, "arguments": args})
            if r.get("isError"):
                raise RuntimeError(f"{tool}: {r}")
        rows.append(stats(f"mcp tools/call {tool}", timed(call, a.n)))
        print(rows[-1])

    if not a.no_smi and shutil.which("nvidia-smi"):
        q = ["nvidia-smi", "--query-gpu=index,name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw",
             "--format=csv,noheader"]
        rows.append(stats("nvidia-smi --query-gpu (shell out)", timed(lambda: subprocess.run(q, check=True, capture_output=True), min(a.n, 200), 3)))
        print(rows[-1])
        p = ["nvidia-smi", "--query-compute-apps=pid,process_name,used_memory", "--format=csv,noheader"]
        rows.append(stats("nvidia-smi --query-compute-apps (shell out)", timed(lambda: subprocess.run(p, check=True, capture_output=True), min(a.n, 200), 3)))
        print(rows[-1])

    # One real response per tool, for the README and articles.
    with open(os.path.join(a.out, "mcp_tool_outputs.json"), "w") as f:
        json.dump(samples, f, indent=2)

    path = os.path.join(a.out, "mcp_latency.csv")
    with open(path, "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["operation", "samples", "p50_ms", "p90_ms", "p99_ms", "mean_ms", "max_ms"])
        w.writerows(rows)
    print("wrote", path)


if __name__ == "__main__":
    main()
