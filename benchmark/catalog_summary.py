"""Validate and summarize the paired full-size HTTP catalog replay."""

import argparse
import csv
import json
from pathlib import Path
from statistics import mean


POLICIES = ("lru", "startup-reserved", "startup+init-reserved")


def measures(run):
    viewers = run["measured_sessions"]
    origin_bytes = run["origin_response_bytes"]
    assert 0 <= origin_bytes <= run["edge_response_bytes"]
    assert 0 <= run["fully_cached_startups"] <= viewers
    assert 0 <= run["metadata_origin_requests"] <= run["startup_origin_requests"] <= run["origin_requests"] <= run["requests"]
    assert 0 <= run["later_segment_hits"] <= run["later_segment_requests"]
    return {
        "fully_cached_startup_pct": 100 * run["fully_cached_startups"] / viewers,
        "origin_mb_per_view": origin_bytes / viewers / 1_000_000,
        "startup_origin_fetches_per_view": run["startup_origin_requests"] / viewers,
        "metadata_fetches_per_view": run["metadata_origin_requests"] / viewers,
        "later_segment_hit_pct": 100 * run["later_segment_hits"] / run["later_segment_requests"],
    }


def run_table(source):
    catalogs = {}
    for run in source["runs"]:
        by_seed = catalogs.setdefault(run["catalog_size"], {})
        case = by_seed.setdefault(run["seed"], {})
        policy = run["policy"]
        assert policy in POLICIES and policy not in case
        for other in case.values():
            for key in ("measured_sessions", "requests", "edge_response_bytes", "later_segment_requests"):
                assert run[key] == other[key], f"unequal paired traces: {key}"
        assert run["measured_sessions"] == source["sessions_per_run"] - source["warmup_sessions"]
        case[policy] = run

    rows = []
    summaries = []
    for size, by_seed in sorted(catalogs.items()):
        data = {policy: [] for policy in POLICIES}
        deltas = []
        for seed, case in sorted(by_seed.items()):
            assert set(case) == set(POLICIES)
            paired = {}
            for policy in POLICIES:
                values = measures(case[policy])
                data[policy].append(values)
                paired[policy] = values
                rows.append({**case[policy], **{key: round(value, 4) for key, value in values.items()}})
            base, candidate = paired["startup-reserved"], paired["startup+init-reserved"]
            deltas.append({key: candidate[key] - base[key] for key in base})
        summaries.append({
            "catalog_size": size,
            "seeds": len(by_seed),
            "measured_sessions_per_policy": sum(
                case["lru"]["measured_sessions"] for case in by_seed.values()),
            "http_requests_all_policies": sum(run["requests"] for case in by_seed.values() for run in case.values()),
            "mean_by_policy": {
                policy: {key: round(mean(row[key] for row in series), 4) for key in series[0]}
                for policy, series in data.items()
            },
            "opt_in_minus_segment_reservation": {
                key: {
                    "mean": round(mean(row[key] for row in deltas), 4),
                    "min": round(min(row[key] for row in deltas), 4),
                    "max": round(max(row[key] for row in deltas), 4),
                }
                for key in deltas[0]
            },
        })
    return rows, summaries


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    args = parser.parse_args()
    source = json.loads(args.source.read_text())
    rows, summaries = run_table(source)
    directory = args.source.parent
    with (directory / "catalog-paired.csv").open("w", newline="") as file:
        writer = csv.DictWriter(file, fieldnames=rows[0].keys())
        writer.writeheader()
        writer.writerows(rows)
    (directory / "catalog-summary.json").write_text(json.dumps(summaries, indent=2) + "\n")
    for result in summaries:
        print(f'{result["catalog_size"]} titles · {result["seeds"]} paired seeds · '
              f'{result["http_requests_all_policies"]:,} measured HTTP requests')
        for policy, row in result["mean_by_policy"].items():
            print(f'  {policy:22} {row["fully_cached_startup_pct"]:5.1f}% fully cached · '
                  f'{row["origin_mb_per_view"]:6.2f} MB origin / view · '
                  f'{row["metadata_fetches_per_view"]:5.2f} metadata fetches / view')


if __name__ == "__main__":
    main()
