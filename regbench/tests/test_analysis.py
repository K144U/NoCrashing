import json
from pathlib import Path

from analysis.stats import bootstrap_median_ci, collect_experiment_runs


def test_bootstrap_median_ci():
    med, lo, hi = bootstrap_median_ci([10.0, 20.0, 30.0])
    assert med == 20.0
    assert 10.0 <= lo <= 20.0 <= hi <= 30.0


def test_collect_experiment_runs(tmp_path: Path):
    run_dir = tmp_path / "w0-x2-r1"
    (run_dir / "load").mkdir(parents=True)
    (run_dir / "meta.json").write_text(
        json.dumps({"design": "w0", "multiple": 2.0, "total_cpu_seconds": 15.0}),
        encoding="utf-8",
    )
    (run_dir / "load" / "summary.json").write_text(
        json.dumps({
            "peak_rate": 80.0,
            "candidates_arrived": 1000,
            "stage3_ok": 950,
            "payments_debited": 950,
            "confirmed_by_deadline": 500,
            "confirmed_by_deadline_share": 500 / 950,
            "unconfirmed_at_deadline": 450,
            "unconfirmed_at_deadline_share": 450 / 950,
            "generator": {"saturated": False},
            "oracle": {
                "unmatched_after_reconciliation": 0,
                "over_allocated_seats": 0,
                "duplicate_or_split_applications": 0,
                "missing_or_corrupted_docs": 0,
                "all_invariants_hold": True,
            },
        }),
        encoding="utf-8",
    )
    rows = collect_experiment_runs(tmp_path)
    assert len(rows) == 1
    assert rows[0]["design"] == "w0"
    assert rows[0]["confirmed_by_deadline"] == 500
    assert rows[0]["cpu_per_1k_confirmed"] == 30.0
    assert rows[0]["all_invariants_hold"] is True
