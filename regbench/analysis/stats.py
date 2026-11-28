"""Bootstrap confidence intervals and run aggregation for RegBench."""
from __future__ import annotations

import json
import random
from pathlib import Path
from statistics import median


def bootstrap_median_ci(values: list[float], n_boot: int = 2000, alpha: float = 0.05, seed: int = 20261121) -> tuple[float, float, float]:
    """Returns (median, ci_low, ci_high) via non-parametric percentile bootstrap."""
    clean = [float(v) for v in values if v is not None]
    if not clean:
        return 0.0, 0.0, 0.0
    med = float(median(clean))
    if len(clean) == 1:
        return med, med, med
    rng = random.Random(seed)
    k = len(clean)
    samples = sorted(float(median(rng.choices(clean, k=k))) for _ in range(n_boot))
    lo_idx = max(0, int((alpha / 2.0) * n_boot))
    hi_idx = min(n_boot - 1, int((1.0 - alpha / 2.0) * n_boot))
    return med, samples[lo_idx], samples[hi_idx]


def collect_experiment_runs(exp_dir: Path) -> list[dict]:
    """Reads meta.json, load/summary.json, and stats/*.json for all runs in exp_dir."""
    out = []
    if not exp_dir.exists():
        return out
    for run_dir in sorted(exp_dir.iterdir()):
        if not run_dir.is_dir():
            continue
        sum_file = run_dir / "load" / "summary.json"
        meta_file = run_dir / "meta.json"
        if not sum_file.exists():
            continue
        summary = json.loads(sum_file.read_text(encoding="utf-8"))
        meta = json.loads(meta_file.read_text(encoding="utf-8")) if meta_file.exists() else {}
        oracle = summary.get("oracle", {})
        confirmed = int(summary.get("confirmed_by_deadline", 0))
        cpu_s = float(meta.get("total_cpu_seconds", 0.0))
        cpu_per_1k = (cpu_s * 1000.0 / confirmed) if confirmed > 0 else 0.0

        out.append({
            "run_name": run_dir.name,
            "design": meta.get("design", ""),
            "multiple": meta.get("multiple", 1.0),
            "peak_rate": summary.get("peak_rate", 0.0),
            "zipf_alpha": meta.get("zipf_alpha"),
            "candidates_arrived": summary.get("candidates_arrived", 0),
            "stage3_ok": summary.get("stage3_ok", 0),
            "payments_debited": summary.get("payments_debited", 0),
            "confirmed_by_deadline": confirmed,
            "confirmed_by_deadline_share": summary.get("confirmed_by_deadline_share", 0.0),
            "unconfirmed_at_deadline": summary.get("unconfirmed_at_deadline", 0),
            "unconfirmed_at_deadline_share": summary.get("unconfirmed_at_deadline_share", 0.0),
            "unmatched_after_reconciliation": oracle.get("unmatched_after_reconciliation", 0),
            "over_allocated_seats": oracle.get("over_allocated_seats", 0),
            "duplicate_or_split_applications": oracle.get("duplicate_or_split_applications", 0),
            "missing_or_corrupted_docs": oracle.get("missing_or_corrupted_docs", 0),
            "all_invariants_hold": oracle.get("all_invariants_hold", True),
            "first_choice_share": summary.get("first_choice_share", 0.0),
            "choice1_arrival_order_tau": summary.get("choice1_arrival_order_tau", 0.0),
            "stage2_p99_ms": summary.get("stage2_p99_ms", 0.0),
            "stage3_p99_ms": summary.get("stage3_p99_ms", 0.0),
            "webhook_p99_ms": summary.get("webhook_p99_ms", 0.0),
            "confirm_p50_ms": summary.get("confirm_p50_ms", 0.0),
            "confirm_p99_ms": summary.get("confirm_p99_ms", 0.0),
            "total_cpu_seconds": cpu_s,
            "cpu_per_1k_confirmed": round(cpu_per_1k, 3),
            "generator_saturated": summary.get("generator", {}).get("saturated", False),
        })
    return out
