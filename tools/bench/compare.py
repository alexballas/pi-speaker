#!/usr/bin/env python3
"""compare.py BEFORE AFTER: markdown before/after table from tools/bench/results/LABEL-*."""
import json, os, statistics, sys

R = os.path.join(os.path.dirname(os.path.abspath(__file__)), "results")
A, B = sys.argv[1], sys.argv[2]
PROCS = ["bluealsa-aplay", "bluealsa", "speakerd", "btreg", "shairport-sync", "nqptp", "upmpdcli", "mpd", "kworker"]


def load(label, name):
    try:
        return json.load(open(f"{R}/{label}-{name}.json"))
    except (OSError, ValueError):
        return None


def lat(label):
    try:
        v = [json.loads(l)["total_ms"]["median"] for l in open(f"{R}/{label}-lat.jsonl") if l.strip()]
        return statistics.median(v) if v else None
    except OSError:
        return None


def row(name, a, b, unit=""):
    if a is None and b is None:
        return
    f = lambda x: "-" if x is None else f"{x:.1f}{unit}"
    d = f"{b - a:+.1f}{unit} ({(b - a) / a * 100:+.0f}%)" if a and b is not None else ""
    print(f"| {name} | {f(a)} | {f(b)} | {d} |")


print(f"| metric | {A} | {B} | change |\n|---|---|---|---|")
for scen in ["idle", "bt", "soak", "dlna-test44", "dlna-test96"]:
    a, b = load(A, scen), load(B, scen)
    if not (a or b):
        continue
    g = lambda x, k: x.get(k) if x else None
    row(f"{scen}: CPU busy", g(a, "cpu_busy_pct"), g(b, "cpu_busy_pct"), "%")
    row(f"{scen}: context switches/s", g(a, "ctxt_per_s"), g(b, "ctxt_per_s"))
    row(f"{scen}: memory used MB", g(a, "mem_used_mb"), g(b, "mem_used_mb"))
    for p in PROCS:
        pa, pb = (a or {}).get("procs", {}).get(p), (b or {}).get("procs", {}).get(p)
        if (pa and pa["cpu_pct"] >= 0.05) or (pb and pb["cpu_pct"] >= 0.05):
            row(f"{scen}: {p} CPU", pa and pa["cpu_pct"], pb and pb["cpu_pct"], "%")
        if p == "mpd" and scen.startswith("dlna"):
            row(f"{scen}: mpd PSS MB", pa and pa["pss_kb"] / 1024, pb and pb["pss_kb"] / 1024)
    for k in ("p50", "min"):
        row(f"{scen}: BT pipe fill {k} ms", (g(a, "btpipe_ms") or {}).get(k), (g(b, "btpipe_ms") or {}).get(k))
row("BT end-to-end latency ms (median of 3 runs)", lat(A), lat(B))
for name in ["web", "webbt"]:
    wa, wb = load(A, name) or {}, load(B, name) or {}
    for k in ["cold_index", "cold_status", "warm_index", "warm_status", "warm_volume"]:
        row(f"{name}: {k} ms", (wa.get(k) or {}).get("median_ms"), (wb.get(k) or {}).get("median_ms"))
