"""Summarize a RegBench experiment directory into CSV and console tables."""
from __future__ import annotations

import csv
import sys
from pathlib import Path

from analysis.stats import bootstrap_median_ci, collect_experiment_runs


def summarize(exp_dir: Path) -> None:
    runs = collect_experiment_runs(exp_dir)
    if not runs:
        print(f"No completed runs found in {exp_dir}")
        return

    out_csv = exp_dir / "runs_collected.csv"
    with out_csv.open("w", newline="", encoding="utf-8") as f:
        w = csv.DictWriter(f, fieldnames=list(runs[0].keys()))
        w.writeheader()
        w.writerows(runs)

    # Group by (design, multiple, zipf_alpha) excluding saturated generator runs.
    groups: dict[tuple, list[dict]] = {}
    for r in runs:
        if r["generator_saturated"]:
            print(f"WARNING: excluding saturated run {r['run_name']}")
            continue
        key = (r["design"], r["multiple"], r["zipf_alpha"])
        groups.setdefault(key, []).append(r)

    print(f"\n=== Summary for {exp_dir.name} ({len(runs)} runs) ===")
    header = f"{'Design':<12} {'Mult':>5} {'Zipf':>5} {'N':>2} {'ConfDeadline%':>14} {'UnconfDeadln%':>14} {'Unmatched':>9} {'CPU/1k':>9} {'Stage3_p99(ms)':>15} {'Invariants':>10}"
    print(header)
    print("-" * len(header))
    for (design, mult, zipf), items in sorted(groups.items(), key=lambda x: (str(x[0][0]), float(x[0][1] or 0), float(x[0][2] or 0))):
        conf_med, _, _ = bootstrap_median_ci([x["confirmed_by_deadline_share"] * 100.0 for x in items])
        unc_med, _, _ = bootstrap_median_ci([x["unconfirmed_at_deadline_share"] * 100.0 for x in items])
        unm_max = max(x["unmatched_after_reconciliation"] for x in items)
        cpu_med, _, _ = bootstrap_median_ci([x["cpu_per_1k_confirmed"] for x in items])
        s3_p99, _, _ = bootstrap_median_ci([x["stage3_p99_ms"] for x in items])
        inv_ok = all(x["all_invariants_hold"] for x in items)
        z_str = f"{zipf:.1f}" if zipf is not None else "-"
        print(f"{design:<12} {mult:>4g}x {z_str:>5} {len(items):>2} {conf_med:>13.1f}% {unc_med:>13.1f}% {unm_max:>9d} {cpu_med:>9.2f} {s3_p99:>15.1f} {'PASS' if inv_ok else 'FAIL':>10}")


if __name__ == "__main__":
    if len(sys.argv) < 2:
        print("usage: python -m analysis.report <runs/experiment_dir>")
        sys.exit(2)
    summarize(Path(sys.argv[1]))
