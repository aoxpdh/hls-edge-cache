"""Summarise collapse experiment runs and draw the comparison figure.

python3 experiments/collapse/analyze.py <run dir> [<run dir> ...] --figure out.png
Each run dir holds runs.jsonl and conditions.json written by run.py.
"""

import argparse
import json
import random
import statistics
from pathlib import Path


def pct(values, q):
    values = sorted(values)
    k = (len(values) - 1) * q
    lo, hi = int(k), min(int(k) + 1, len(values) - 1)
    return values[lo] + (values[hi] - values[lo]) * (k - lo)


def bootstrap_median_diff(a, b, reps=5000, seed=1):
    """95% CI of median(a) - median(b) over repetitions (the unit of resampling)."""
    rng = random.Random(seed)
    diffs = []
    for _ in range(reps):
        ra = [rng.choice(a) for _ in a]
        rb = [rng.choice(b) for _ in b]
        diffs.append(statistics.median(ra) - statistics.median(rb))
    return pct(diffs, 0.025), pct(diffs, 0.975)


def summarise(run_dir):
    runs = [json.loads(l) for l in (run_dir / "runs.jsonl").read_text().splitlines() if l.strip()]
    cond = json.loads((run_dir / "conditions.json").read_text())
    rows = []
    for n in sorted({r["viewers"] for r in runs}):
        per = {}
        for mode in ("off", "on"):
            sel = [r for r in runs if r["viewers"] == n and r["mode"] == mode]
            seg0 = [x for r in sel for x in r["seg0_ms"] if x is not None]
            # one value per repetition: the median viewer and the slowest viewer
            rep_median = [statistics.median([x for x in r["seg0_ms"] if x is not None]) for r in sel]
            rep_max = [max(x for x in r["seg0_ms"] if x is not None) for r in sel]
            per[mode] = {
                "reps": len(sel), "ok": sum(r["ok"] for r in sel), "viewer_starts": len(seg0),
                "origin_requests_median": statistics.median(r["origin_requests"] for r in sel),
                "origin_requests_range": [min(r["origin_requests"] for r in sel), max(r["origin_requests"] for r in sel)],
                "origin_mb_median": statistics.median(r["origin_bytes"] for r in sel) / 1e6,
                "seg0_ms_median": statistics.median(seg0), "seg0_ms_p95": pct(seg0, 0.95),
                "rep_median_ms": rep_median, "rep_slowest_ms": rep_max,
            }
        lo, hi = bootstrap_median_diff(per["off"]["rep_slowest_ms"], per["on"]["rep_slowest_ms"])
        rows.append({"viewers": n, **{f"{m}": per[m] for m in per},
                     "slowest_viewer_saving_ms_ci95": [lo, hi]})
    return {"conditions": cond, "rows": rows}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("dirs", nargs="+", type=Path)
    ap.add_argument("--figure", type=Path)
    args = ap.parse_args()
    summaries = {}
    for d in args.dirs:
        s = summarise(d)
        summaries[d.name] = s
        (d / "summary.json").write_text(json.dumps(s, indent=1))
        loss = s["conditions"]["loss_percent"]
        print(f"\n== {d.name}  (RTT {s['conditions']['delay_ms']} ms, origin loss {loss}%)")
        print("viewers | origin req off→on | origin MB off→on | seg0 median ms off→on | seg0 p95 off→on | slowest-viewer saving 95% CI")
        for r in s["rows"]:
            off, on = r["off"], r["on"]
            print(f"{r['viewers']:>7} | {off['origin_requests_median']:>5}→{on['origin_requests_median']:<3} | "
                  f"{off['origin_mb_median']:6.2f}→{on['origin_mb_median']:5.2f} | "
                  f"{off['seg0_ms_median']:6.0f}→{on['seg0_ms_median']:5.0f} | "
                  f"{off['seg0_ms_p95']:6.0f}→{on['seg0_ms_p95']:5.0f} | "
                  f"[{r['slowest_viewer_saving_ms_ci95'][0]:.0f}, {r['slowest_viewer_saving_ms_ci95'][1]:.0f}] ms"
                  f"  (ok {off['ok']}/{off['reps']}, {on['ok']}/{on['reps']})")
    if args.figure:
        import matplotlib
        matplotlib.use("Agg")
        import matplotlib.pyplot as plt
        fig, axes = plt.subplots(1, 2, figsize=(10, 4))
        for name, s in summaries.items():
            loss = s["conditions"]["loss_percent"]
            ns = [r["viewers"] for r in s["rows"]]
            for mode, color, marker in (("off", "#b9c0c7", "o"), ("on", "#22a55b", "s")):
                axes[0].plot(ns, [r[mode]["origin_requests_median"] for r in s["rows"]], marker=marker, color=color,
                             linestyle="-" if loss == 0 else "--", label=f"collapse {mode}, loss {loss:g}%")
                axes[1].plot(ns, [r[mode]["seg0_ms_p95"] for r in s["rows"]], marker=marker, color=color,
                             linestyle="-" if loss == 0 else "--", label=f"collapse {mode}, loss {loss:g}%")
        axes[0].set(xlabel="viewers starting together", ylabel="origin requests per start burst",
                    title="[measured] origin load", xscale="log", yscale="log")
        axes[1].set(xlabel="viewers starting together", ylabel="time to segment 0, p95 (ms)",
                    title="[measured] startup tail", xscale="log")
        for ax in axes:
            ax.grid(alpha=0.3)
            ax.spines[["top", "right"]].set_visible(False)
        axes[1].legend(frameon=False, fontsize=8)
        fig.tight_layout()
        fig.savefig(args.figure, dpi=160)
        print("figure:", args.figure)


if __name__ == "__main__":
    main()
