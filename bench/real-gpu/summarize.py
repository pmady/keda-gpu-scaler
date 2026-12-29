#!/usr/bin/env python3
"""summarize.py RESULTS_DIR: turn raw CSVs into tables for BENCHMARKS.md
(summary.md) and the paper (summary.tex). Standard library only.
Reports median and [min, max] over runs; never a single best run."""
import csv
import os
import statistics
import sys
from collections import defaultdict

d = sys.argv[1] if len(sys.argv) > 1 else "."
md, tex = [], []


def rows(name):
    p = os.path.join(d, name)
    return list(csv.DictReader(open(p))) if os.path.exists(p) else []


def table(title, header, body):
    md.append(f"\n### {title}\n")
    md.append("| " + " | ".join(header) + " |")
    md.append("|" + "---|" * len(header))
    md.extend("| " + " | ".join(map(str, r)) + " |" for r in body)


env = os.path.join(d, "env", "gpu.csv")
if os.path.exists(env):
    md.append("Hardware (env/gpu.csv):\n\n```\n" + open(env).read().strip() + "\n```")

for f, unit in (("nvml_latency.csv", "us"), ("grpc_latency.csv", "us"), ("mcp/mcp_latency.csv", "ms")):
    r = rows(f)
    if r:
        table(f"{f} ({unit})", ["operation", "n", "p50", "p90", "p99", "max"],
              [[x["operation"], x["samples"], x[f"p50_{unit}"], x[f"p90_{unit}"], x[f"p99_{unit}"], x[f"max_{unit}"]] for x in r])

for f in ("scaler_memory.csv", "image_pull.csv", "coldstart.csv"):
    r = rows(f)
    if r:
        table(f, list(r[0].keys()), [list(x.values()) for x in r])

runs = rows("scale_runs.csv")
if runs:
    cols = [("metric_cross_s", "load to threshold"), ("scale_decision_s", "load to scale decision"),
            ("decision_after_cross_s", "threshold to decision"), ("pod_ready_s", "load to new replica Ready"),
            ("model_load_s", "container start to Ready"), ("scale_in_s", "load stop to scale-in")]
    g = defaultdict(list)
    for r in runs:
        g[(r["mode"], r["model"].split("/")[-1])].append(r)

    def cell(vals):
        v = sorted(float(x) for x in vals if x not in ("", None))
        if not v:
            return "n/a"
        return f"{statistics.median(v):.1f} [{v[0]:.1f}, {v[-1]:.1f}]"

    body = []
    for (mode, model), rs in sorted(g.items()):
        ok = [r for r in rs if r["completed"] == "yes"]
        body.append([mode, model, f"{len(ok)}/{len(rs)}"] + [cell(r[c] for r in ok) for c, _ in cols])
    table("Scale-out timeline, seconds: median [min, max]", ["mode", "model", "ok/runs"] + [h for _, h in cols], body)

    tex.append(r"\begin{tabular}{l l r r r r}")
    tex.append(r"\toprule")
    tex.append(r"Trigger & Model & Threshold$\rightarrow$decision & Load$\rightarrow$decision & Load$\rightarrow$Ready & Model load \\")
    tex.append(r"\midrule")
    for (mode, model), rs in sorted(g.items()):
        ok = [r for r in rs if r["completed"] == "yes"]
        c = lambda k: cell(r[k] for r in ok).replace("[", "{\\footnotesize[").replace("]", "]}")
        tex.append(f"\\texttt{{{mode}}} & {model} & {c('decision_after_cross_s')} & {c('scale_decision_s')} & {c('pod_ready_s')} & {c('model_load_s')} \\\\")
    tex.append(r"\bottomrule")
    tex.append(r"\end{tabular}")

open(os.path.join(d, "summary.md"), "w").write("\n".join(md) + "\n")
if tex:
    open(os.path.join(d, "summary.tex"), "w").write("\n".join(tex) + "\n")
print("\n".join(md))
