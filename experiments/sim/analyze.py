"""Summarise the trace-driven policy simulation.

Usage: python analyze.py <sim.json> [<sim.json> ...] --out <dir>
Means over seeds with 95% bootstrap intervals; differences against LRU are
paired by seed (same request sequence).
"""
import argparse
import json
import random
from collections import defaultdict
from pathlib import Path

POLICIES = ["lru", "startup-reserved", "startup+init-reserved", "aging-lfu"]
METRICS = [
    ("startup_object_hit_ratio", "startup-object hit ratio", 100, "%"),
    ("sessions_startup_all_hit", "sessions with no startup miss", 100, "%"),
    ("byte_hit_ratio", "byte hit ratio", 100, "%"),
    ("origin_mb_per_session", "origin MB per session", 1, " MB"),
    ("model_startup_delay_mean_ms", "modelled startup delay, mean", 1, " ms"),
    ("model_startup_delay_over_500ms", "sessions with modelled delay > 500 ms", 100, "%"),
]


def ci(values, reps=4000, seed=1):
    rng = random.Random(seed)
    n = len(values)
    means = sorted(sum(rng.choice(values) for _ in range(n)) / n for _ in range(reps))
    return sum(values) / n, means[int(0.025 * reps)], means[int(0.975 * reps) - 1]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("files", nargs="+")
    ap.add_argument("--out", required=True)
    args = ap.parse_args()
    rows = [r for f in args.files for r in json.loads(Path(f).read_text())]
    groups = defaultdict(list)
    for r in rows:
        groups[(r["zipf_s"], r["capacity_mib"], r["policy"])].append(r)

    summary = []
    for (z, cap, pol), rs in sorted(groups.items(), key=lambda kv: (kv[0][0], kv[0][1], POLICIES.index(kv[0][2]))):
        base = {r["seed"]: r for r in groups[(z, cap, "lru")]}
        entry = {"zipf_s": z, "capacity_mib": cap, "policy": pol, "seeds": len(rs)}
        for key, _, scale, _ in METRICS:
            mean, lo, hi = ci([r[key] * scale for r in rs])
            entry[key] = [round(mean, 3), round(lo, 3), round(hi, 3)]
            if pol != "lru":
                d, dlo, dhi = ci([(r[key] - base[r["seed"]][key]) * scale for r in rs])
                entry[key + "_vs_lru"] = [round(d, 3), round(dlo, 3), round(dhi, 3)]
        summary.append(entry)
    out = Path(args.out)
    out.mkdir(parents=True, exist_ok=True)
    (out / "sim-summary.json").write_text(json.dumps(summary, indent=1))

    lines = ["| Zipf s | Cache | Policy | Startup-object hits | No startup miss | Byte hits | Origin MB/session | Modelled delay mean | > 500 ms |",
             "| ---: | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |"]
    for e in summary:
        cells = [f"{e[k][0]:.1f}{u}" for k, _, _, u in METRICS]
        lines.append(f"| {e['zipf_s']} | {e['capacity_mib']} MiB | {e['policy']} | " + " | ".join(cells) + " |")
    (out / "sim-summary.md").write_text("\n".join(lines) + "\n")
    print("\n".join(lines))

    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    colors = {"lru": "#2a78d6", "startup-reserved": "#eb6834", "startup+init-reserved": "#1baf7a", "aging-lfu": "#eda100"}
    plt.rcParams.update({"figure.facecolor": "#fcfcfb", "axes.facecolor": "#fcfcfb", "axes.spines.top": False,
                         "axes.spines.right": False, "axes.grid": True, "grid.color": "#e4e3df", "axes.axisbelow": True})
    fig, axes = plt.subplots(1, 2, figsize=(9.6, 3.8))
    caps = sorted({e["capacity_mib"] for e in summary if e["zipf_s"] == 1.0})
    for ax, (key, title, ylabel) in zip(axes, [
            ("sessions_startup_all_hit", "[simulation] sessions with no startup miss", "% of sessions"),
            ("byte_hit_ratio", "[simulation] byte hit ratio", "% of bytes")]):
        width = 0.2
        for i, pol in enumerate(POLICIES):
            es = [next(e for e in summary if e["zipf_s"] == 1.0 and e["capacity_mib"] == c and e["policy"] == pol) for c in caps]
            xs = [j + (i - 1.5) * (width + 0.01) for j in range(len(caps))]
            means = [e[key][0] for e in es]
            err = [[m - e[key][1] for m, e in zip(means, es)], [e[key][2] - m for m, e in zip(means, es)]]
            ax.bar(xs, means, width, color=colors[pol], label=pol, yerr=err, capsize=2, ecolor="#52514e")
        ax.set_xticks(range(len(caps)), [f"{c} MiB" for c in caps])
        ax.set_title(title, loc="left", fontsize=10.5)
        ax.set_ylabel(ylabel)
        ax.grid(axis="x", visible=False)
    axes[0].legend(frameon=False, fontsize=8, loc="upper left")
    fig.suptitle("100 clips, Zipf s = 1.0, popularity shift at half time, 30 seeds (95% bootstrap CI)", fontsize=9, x=0.01, ha="left")
    fig.tight_layout()
    fig.savefig(out / "sim-policies.png", dpi=170)


if __name__ == "__main__":
    main()
