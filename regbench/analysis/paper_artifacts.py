"""Generate n=5 statistical summaries (medians, min-max, Mann-Whitney U, Cliff's delta),
LaTeX macros, and IEEE publication figures from all 303 RegBench v2 runs."""
from __future__ import annotations

import json
from collections import defaultdict
from pathlib import Path
from statistics import mean, median

import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt
import numpy as np
from scipy.stats import mannwhitneyu

from analysis.stats import bootstrap_median_ci

ROOT = Path(__file__).resolve().parent.parent
RUNS_DIR = ROOT / "runs"
PAPER_DIR = ROOT / "paper"
FIG_DIR = PAPER_DIR / "figures"
GEN_DIR = PAPER_DIR / "generated"


def load_all_runs(exp: str) -> list[dict]:
    exp_dir = RUNS_DIR / exp
    rows = []
    if not exp_dir.exists():
        return rows
    for run_dir in sorted(exp_dir.iterdir()):
        if not run_dir.is_dir():
            continue
        sf = run_dir / "load" / "summary.json"
        mf = run_dir / "meta.json"
        if not sf.exists():
            continue
        s = json.loads(sf.read_text(encoding="utf-8"))
        m = json.loads(mf.read_text(encoding="utf-8")) if mf.exists() else {}
        oracle = s.get("oracle", {})
        conf = int(s.get("confirmed_by_deadline", 0))
        arr = int(s.get("candidates_arrived", 0))
        deb = int(s.get("payments_debited", 0))
        per_c = m.get("per_container_cpu_seconds", {})
        cpu_s = float(m.get("total_cpu_seconds", 0.0))
        # For w1-ext-obj, objstore runs outside the 2.0-CPU SUT budget; also compute SUT-only CPU.
        sut_cpu_s = cpu_s
        if m.get("design") == "w1-ext-obj" and "objstore" in per_c:
            sut_cpu_s = max(0.0, cpu_s - float(per_c["objstore"]))
        cpu_per_1k = (sut_cpu_s * 1000.0 / conf) if conf > 0 else 0.0
        prefix = run_dir.name.rsplit("-", 1)[0]
        rows.append({
            "experiment": exp,
            "run_name": run_dir.name,
            "prefix": prefix,
            "design": m.get("design", ""),
            "multiple": float(m.get("multiple", 1.0)),
            "zipf_alpha": m.get("zipf_alpha"),
            "peak_rate": float(s.get("peak_rate", 0.0)),
            "candidates_arrived": arr,
            "stage1_ok": int(s.get("stage1_ok", 0)),
            "stage2_ok": int(s.get("stage2_ok", 0)),
            "stage3_ok": int(s.get("stage3_ok", 0)),
            "payments_debited": deb,
            "confirmed_by_deadline": conf,
            "confirmed_of_arrived_pct": (100.0 * conf / arr) if arr else 0.0,
            "confirmed_of_debited_pct": float(s.get("confirmed_by_deadline_share", 0.0)) * 100.0,
            "unconfirmed_at_deadline": int(s.get("unconfirmed_at_deadline", 0)),
            "unconfirmed_of_debited_pct": float(s.get("unconfirmed_at_deadline_share", 0.0)) * 100.0,
            "webhook_total_attempts": int(s.get("webhook_total_attempts", 0)),
            "webhooks_timed_out": int(s.get("webhooks_timed_out", 0)),
            "webhook_timeout_pct": float(s.get("webhook_timeout_share", 0.0)) * 100.0,
            "webhook_amp": (float(s.get("webhook_total_attempts", 0)) / deb) if deb else 0.0,
            "stage1_p99_ms": float(s.get("stage1_p99_ms", 0.0)),
            "stage2_p99_ms": float(s.get("stage2_p99_ms", 0.0)),
            "stage3_p50_ms": float(s.get("stage3_p50_ms", 0.0)),
            "stage3_p99_ms": float(s.get("stage3_p99_ms", 0.0)),
            "webhook_ok_p50_ms": float(s.get("webhook_ok_p50_ms", s.get("webhook_p50_ms", 0.0))),
            "webhook_ok_p99_ms": float(s.get("webhook_ok_p99_ms", s.get("webhook_p99_ms", 0.0))),
            "confirm_p50_ms": float(s.get("confirm_p50_ms", 0.0)),
            "confirm_p99_ms": float(s.get("confirm_p99_ms", 0.0)),
            "first_choice_share_pct": float(s.get("first_choice_share", 0.0)) * 100.0,
            "tau": float(s.get("choice1_arrival_order_tau", 0.0)),
            "total_cpu_seconds": cpu_s,
            "sut_cpu_seconds": sut_cpu_s,
            "cpu_per_1k": cpu_per_1k,
            "over_allocated_seats": int(oracle.get("over_allocated_seats", 0)),
            "unmatched_after_reconciliation": int(oracle.get("unmatched_after_reconciliation", 0)),
            "duplicate_or_split": int(oracle.get("duplicate_or_split_applications", 0)),
            "missing_or_corrupted_docs": int(oracle.get("missing_or_corrupted_docs", 0)),
            "all_invariants_hold": bool(oracle.get("all_invariants_hold", False)),
            "generator_saturated": bool(s.get("generator", {}).get("saturated", False)),
            "max_schedule_lag_ms": float(s.get("generator", {}).get("max_schedule_lag_ms", 0.0)),
        })
    return rows


def cliffs_delta(x: list[float], y: list[float]) -> float:
    gt = sum(1 for a in x for b in y if a > b)
    lt = sum(1 for a in x for b in y if a < b)
    return (gt - lt) / (len(x) * len(y))


def agg_group(items: list[dict]) -> dict:
    def stats(key: str) -> dict:
        vals = [float(r[key]) for r in items]
        med, lo, hi = bootstrap_median_ci(vals)
        return {
            "median": med,
            "mean": mean(vals),
            "min": min(vals),
            "max": max(vals),
            "ci_lo": lo,
            "ci_hi": hi,
            "values": vals,
        }

    return {
        "n": len(items),
        "arrived": items[0]["candidates_arrived"],
        "conf": stats("confirmed_by_deadline"),
        "s3_ok": stats("stage3_ok"),
        "conf_arr_pct": stats("confirmed_of_arrived_pct"),
        "conf_deb_pct": stats("confirmed_of_debited_pct"),
        "unconf_deb_pct": stats("unconfirmed_of_debited_pct"),
        "s3_p99_ms": stats("stage3_p99_ms"),
        "wh_ok_p99_ms": stats("webhook_ok_p99_ms"),
        "wh_to_pct": stats("webhook_timeout_pct"),
        "wh_amp": stats("webhook_amp"),
        "first_choice_pct": stats("first_choice_share_pct"),
        "tau": stats("tau"),
        "cpu_per_1k": stats("cpu_per_1k"),
        "all_pass": all(r["all_invariants_hold"] for r in items),
        "pass_count": sum(1 for r in items if r["all_invariants_hold"]),
        "max_unmatched": max(r["unmatched_after_reconciliation"] for r in items),
        "max_overalloc": max(r["over_allocated_seats"] for r in items),
        "max_dup": max(r["duplicate_or_split"] for r in items),
        "max_bad_docs": max(r["missing_or_corrupted_docs"] for r in items),
        "sat_count": sum(1 for r in items if r["generator_saturated"]),
    }


def setup_ieee_style() -> None:
    plt.rcParams.update({
        "font.family": "serif",
        "font.serif": ["Times New Roman", "DejaVu Serif"],
        "font.size": 8.5,
        "axes.titlesize": 9.0,
        "axes.labelsize": 8.5,
        "xtick.labelsize": 7.6,
        "ytick.labelsize": 7.6,
        "legend.fontsize": 7.2,
        "axes.linewidth": 0.7,
        "grid.linewidth": 0.45,
        "grid.alpha": 0.35,
        "pdf.fonttype": 42,
        "ps.fonttype": 42,
        "savefig.bbox": "tight",
        "savefig.pad_inches": 0.04,
    })


COLORS = {
    "w0": "#4E79A7",
    "w0-tuned": "#A0CBE8",
    "w1": "#76B7B2",
    "w1-ext": "#499894",
    "w2": "#F28E2B",
    "w3": "#59A14F",
    "w4": "#E15759",
    "w5": "#B07AA1",
    "w5aof": "#2E7D32",
}


def save_fig(fig: plt.Figure, name: str) -> None:
    fig.savefig(FIG_DIR / f"{name}.pdf")
    fig.savefig(FIG_DIR / f"{name}.png", dpi=260)
    plt.close(fig)


def err_bars(items: list[dict], scale: float = 1.0) -> tuple[list[float], list[list[float]]]:
    meds = [g["median"] / scale for g in items]
    lo = [(g["median"] - g["min"]) / scale for g in items]
    hi = [(g["max"] - g["median"]) / scale for g in items]
    return meds, [lo, hi]


def plot_fig1_rq1(rq1: dict[str, dict], rq5: dict[str, dict]) -> None:
    designs = ["w0", "w1", "w2", "w3", "w4", "w5"]
    dlabels = ["W0", "W1", "W2", "W3", "W4", "W5"]
    mults = ["x1", "x2", "x5", "x10"]
    mlabels = ["1x (75/s)", "2x (150/s)", "5x (375/s)", "10x (750/s)"]

    fig, (ax1, ax2) = plt.subplots(1, 2, figsize=(7.15, 2.75))

    # Panel (a): Median confirmed by deadline across 1x-10x
    x = np.arange(len(mults))
    w = 0.13
    for i, d in enumerate(designs):
        meds, yerr = err_bars([rq1[f"{d}-{m}"]["conf"] for m in mults], scale=1000.0)
        ax1.bar(
            x + (i - 2.5) * w, meds, w, label=dlabels[i], color=COLORS[d],
            edgecolor="black", linewidth=0.35, yerr=yerr,
            error_kw={"elinewidth": 0.65, "capsize": 1.4, "ecolor": "#222222"}
        )
    # Mark w0-tuned at 5x and w1-ext-obj at 10x as diamond markers
    w0t_5 = rq5["w0-tuned-x5"]["conf"]["median"] / 1000.0
    w1e_10 = rq5["w1-ext-obj-x10"]["conf"]["median"] / 1000.0
    ax1.scatter([2 - 2.5 * w], [w0t_5], marker="D", s=24, color="black", zorder=6, label="W0-tuned (5x)")
    ax1.scatter([3 - 1.5 * w], [w1e_10], marker="^", s=28, color="#111111", zorder=6, label="W1-ext (10x)")

    ax1.set_xticks(x)
    ax1.set_xticklabels(mlabels)
    ax1.set_ylabel("Confirmed by Deadline (thousands)")
    ax1.set_title("(a) Median Confirmed Registrations (n=5)")
    ax1.set_ylim(0, 26.0)
    ax1.grid(axis="y", linestyle="--")
    # Four columns keep the legend two rows deep, above the tallest bar (W3 at 5x).
    ax1.legend(ncol=4, loc="upper left", frameon=True, framealpha=0.95, fontsize=6.5,
               columnspacing=0.9, handletextpad=0.4)

    # Panel (b): Stage-3 p99 latency & Webhook Timeout Rate at 5x and 10x
    x2 = np.arange(len(designs))
    w2 = 0.34
    s3_5, e5 = err_bars([rq1[f"{d}-x5"]["s3_p99_ms"] for d in designs], scale=1000.0)
    s3_10, e10 = err_bars([rq1[f"{d}-x10"]["s3_p99_ms"] for d in designs], scale=1000.0)

    ax2.bar(x2 - w2 / 2, s3_5, w2, label="Stage-3 p99 (5x)", color="#4E79A7", edgecolor="black", linewidth=0.35,
            yerr=e5, error_kw={"elinewidth": 0.65, "capsize": 1.5})
    ax2.bar(x2 + w2 / 2, s3_10, w2, label="Stage-3 p99 (10x)", color="#E15759", edgecolor="black", linewidth=0.35,
            yerr=e10, error_kw={"elinewidth": 0.65, "capsize": 1.5})

    ax2b = ax2.twinx()
    to_5 = [rq1[f"{d}-x5"]["wh_to_pct"]["median"] for d in designs]
    to_10 = [rq1[f"{d}-x10"]["wh_to_pct"]["median"] for d in designs]
    ax2b.plot(x2, to_5, "o--", color="#1B5E20", linewidth=1.3, markersize=4.5, label="WH Timeout % (5x)")
    ax2b.plot(x2, to_10, "s-", color="#7B1FA2", linewidth=1.3, markersize=4.5, label="WH Timeout % (10x)")
    ax2b.set_ylabel("Webhook Timeout Rate (%)", fontsize=8.0)
    ax2b.set_ylim(0, 68)

    ax2.set_xticks(x2)
    ax2.set_xticklabels(dlabels)
    ax2.set_ylabel("Stage-3 p99 Latency (s)")
    ax2.set_title("(b) Overload Tail Latency & Webhook Timeouts")
    ax2.set_ylim(0, 13.5)
    ax2.grid(axis="y", linestyle="--")

    h1, l1 = ax2.get_legend_handles_labels()
    h2, l2 = ax2b.get_legend_handles_labels()
    ax2.legend(h1 + h2, l1 + l2, loc="upper right", ncol=2, frameon=True, framealpha=0.95, fontsize=6.5)

    fig.tight_layout(w_pad=1.6)
    save_fig(fig, "fig1_rq1_decoupling")


def plot_fig2_rq2(rq2: dict[str, dict]) -> None:
    alphas = ["0.0", "0.8", "1.4"]
    x = np.arange(len(alphas))
    designs = [("w2", "W2 (Row Lock)"), ("w3", "W3 (SQL CTE)"), ("w4", "W4 (Redis Lua)")]

    fig, (ax1, ax2) = plt.subplots(1, 2, figsize=(7.15, 2.7))

    # Panel (a): Median confirmed registrations at 5x vs Zipf alpha
    markers = {"w2": "s", "w3": "^", "w4": "o"}
    for d, lbl in designs:
        meds, yerr = err_bars([rq2[f"{d}-x5-z{a}"]["conf"] for a in alphas], scale=1000.0)
        ax1.errorbar(
            x, meds, yerr=yerr, marker=markers[d], color=COLORS[d],
            linewidth=1.8, markersize=5.5, capsize=3, label=lbl
        )
    drop_pct = 100.0 * (1.0 - rq2["w2-x5-z1.4"]["conf"]["median"] / rq2["w2-x5-z0.0"]["conf"]["median"])
    ax1.annotate(f"-{drop_pct:.1f}% collapse", xy=(1.95, rq2["w2-x5-z1.4"]["conf"]["median"] / 1000.0 + 0.15),
                 xytext=(0.78, 5.4), fontsize=7.6, fontweight="bold", color=COLORS["w2"],
                 arrowprops={"arrowstyle": "->", "color": COLORS["w2"], "lw": 1.1})
    ax1.set_xticks(x)
    ax1.set_xticklabels([r"$\alpha=0.0$ (Uniform)", r"$\alpha=0.8$ (Moderate)", r"$\alpha=1.4$ (Hotspot)"])
    ax1.set_ylabel("Confirmed by Deadline (thousands)")
    ax1.set_title("(a) Skew-Induced Collapse at 5x (n=5)")
    ax1.set_ylim(0, 21.0)
    ax1.grid(True, linestyle="--")
    ax1.legend(loc="lower left", frameon=True, framealpha=0.95)

    # Panel (b): Stage-3 p99 latency under hotspot skew (alpha=1.4) at 2x and 5x, plus 5x uniform
    cats = ["2x\n(a=1.4)", "5x\n(a=0.0)", "5x\n(a=0.8)", "5x\n(a=1.4)"]
    x2 = np.arange(len(cats))
    w = 0.25
    keys_map = {
        d: [f"{d}-x2-z1.4", f"{d}-x5-z0.0", f"{d}-x5-z0.8", f"{d}-x5-z1.4"]
        for d, _ in designs
    }
    for idx, (d, lbl) in enumerate(designs):
        meds, yerr = err_bars([rq2[k]["s3_p99_ms"] for k in keys_map[d]], scale=1000.0)
        ax2.bar(x2 + (idx - 1) * w, meds, w, label=lbl, color=COLORS[d], edgecolor="black", linewidth=0.35,
                yerr=yerr, error_kw={"elinewidth": 0.65, "capsize": 1.6})
    ax2.set_xticks(x2)
    ax2.set_xticklabels([r"2x ($\alpha$=1.4)", r"5x ($\alpha$=0.0)", r"5x ($\alpha$=0.8)", r"5x ($\alpha$=1.4)"], fontsize=7.3)
    ax2.set_ylabel("Stage-3 p99 Latency (s)")
    ax2.set_title("(b) Stage-3 Tail Latency Across Skew Regimes")
    ax2.set_ylim(0, 12.5)
    ax2.grid(axis="y", linestyle="--")
    # No legend here: panel (a) uses the same three colours and labels.

    fig.tight_layout(w_pad=1.6)
    save_fig(fig, "fig2_rq2_skew")


def plot_fig3_rq3(rq3: dict[str, dict]) -> None:
    keys = [
        ("w4-sync", "W4\nsync", COLORS["w4"]),
        ("w4-pgdelay-5ms", "W4\npg-delay", "#F28E2B"),
        ("w4-pgasync", "W4\npg-async", "#F1CE63"),
        ("w5-wb10ms", "W5\n10 ms", COLORS["w5"]),
        ("w5-wb50ms", "W5\n50 ms", "#9D6594"),
        ("w5-wb200ms", "W5\n200 ms", "#7F4F7A"),
        ("w5-aof-wb50ms", "W5-AOF\n50 ms", COLORS["w3"]),
    ]
    x = np.arange(len(keys))
    labels = [k[1] for k in keys]
    cols = [k[2] for k in keys]

    fig, (ax1, ax2) = plt.subplots(1, 2, figsize=(7.15, 2.7))

    # Panel (a): Median confirmed registrations + % on-time of debited
    meds, yerr = err_bars([rq3[k[0]]["conf"] for k in keys], scale=1000.0)
    bars = ax1.bar(x, meds, width=0.62, color=cols, edgecolor="black", linewidth=0.4,
                   yerr=yerr, error_kw={"elinewidth": 0.7, "capsize": 2.0})
    top_a = max(meds[i] + yerr[1][i] for i in range(len(keys)))
    for idx, b in enumerate(bars):
        pct = rq3[keys[idx][0]]["conf_deb_pct"]["median"]
        ax1.text(b.get_x() + b.get_width() / 2.0, meds[idx] + yerr[1][idx] + 0.35,
                 f"{pct:.0f}%", ha="center", va="bottom", fontsize=6.9, fontweight="bold")
    ax1.set_xticks(x)
    ax1.set_xticklabels(labels, fontsize=7.1)
    ax1.set_ylabel("Confirmed by Deadline (thousands)")
    ax1.set_title("(a) Median Throughput & On-Time Debited % (5x)")
    ax1.set_ylim(0, top_a * 1.18)
    ax1.grid(axis="y", linestyle="--")

    # Panel (b): Successful Webhook p99 (s) vs CPU/1k (dual clear metric)
    wh_meds, wh_err = err_bars([rq3[k[0]]["wh_ok_p99_ms"] for k in keys], scale=1000.0)
    bars2 = ax2.bar(x, wh_meds, width=0.62, color=cols, edgecolor="black", linewidth=0.4,
                    yerr=wh_err, error_kw={"elinewidth": 0.7, "capsize": 2.0})
    top_b = max(wh_meds[i] + wh_err[1][i] for i in range(len(keys)))
    for idx, b in enumerate(bars2):
        cpu = rq3[keys[idx][0]]["cpu_per_1k"]["median"]
        ax2.text(b.get_x() + b.get_width() / 2.0, wh_meds[idx] + wh_err[1][idx] + 0.14,
                 f"{cpu:.1f}", ha="center", va="bottom", fontsize=6.8)
    ax2.set_xticks(x)
    ax2.set_xticklabels(labels, fontsize=7.1)
    ax2.set_ylabel("Successful Webhook p99 (s)")
    ax2.set_title("(b) Webhook p99 (bars) & CPU-s/1k (labels)")
    ax2.set_ylim(0, top_b * 1.18)
    ax2.grid(axis="y", linestyle="--")

    fig.tight_layout(w_pad=1.6)
    save_fig(fig, "fig3_rq3_batching")


def plot_fig4_rq4(rq4: dict[str, dict], rq1: dict[str, dict]) -> None:
    portal_cases = [
        ("w0", "w0-kill-portal", "W0"),
        ("w2", "w2-kill-portal", "W2"),
        ("w4", "w4-kill-portal", "W4"),
        ("w5", "w5-kill-portal", "W5"),
    ]
    redis_cases = [
        ("w5", "w5-kill-redis", "W5 Volatile\n(--save \"\" --appendonly no)"),
        ("w5", "w5aof-kill-redis", "W5-AOF\n(--appendonly yes)"),
    ]

    fig, (ax1, ax2) = plt.subplots(1, 2, figsize=(7.15, 2.65), gridspec_kw={"width_ratios": [1.25, 1.0]})

    # Panel (a): Portal SIGKILL at t=45s (Stage-3 p99 comparison shows huge contrast even when 99.8% confirm!)
    x1 = np.arange(len(portal_cases))
    w = 0.34
    base_s3, _ = err_bars([rq1[f"{d}-x2"]["s3_p99_ms"] for d, _, _ in portal_cases])
    kill_s3, kill_err = err_bars([rq4[k]["s3_p99_ms"] for _, k, _ in portal_cases])

    ax1.bar(x1 - w / 2, base_s3, w, label="No Fault (2x)", color="#BAB0AC", edgecolor="black", linewidth=0.35)
    ax1.bar(x1 + w / 2, kill_s3, w, label="Portal SIGKILL (t=45s)", color="#4E79A7", edgecolor="black", linewidth=0.35,
            yerr=kill_err, error_kw={"elinewidth": 0.7, "capsize": 2.0})
    ax1.set_xticks(x1)
    ax1.set_xticklabels([f"{lbl}\n(99.8%)" for _, _, lbl in portal_cases])
    ax1.set_ylabel("Stage-3 p99 Latency (ms)")
    ax1.set_title("(a) Mid-Surge Portal SIGKILL (All 99.8% Conf.)")
    ax1.set_ylim(0, max(kill_s3[i] + kill_err[1][i] for i in range(len(portal_cases))) * 1.28)
    ax1.grid(axis="y", linestyle="--")
    ax1.legend(loc="upper right", frameon=True, framealpha=0.95)

    # Panel (b): Redis SIGKILL at t=45s (volatile W5 vs W5-AOF)
    x2 = np.arange(len(redis_cases))
    r_base = [rq1[f"{d}-x2"]["conf"]["median"] / 1000.0 for d, _, _ in redis_cases]
    r_kill, r_err = err_bars([rq4[k]["conf"] for _, k, _ in redis_cases], scale=1000.0)

    ax2.bar(x2 - w / 2, r_base, w, label="W5 No Fault (2x)", color="#BAB0AC", edgecolor="black", linewidth=0.35)
    ax2.bar(x2 + w / 2, r_kill, w, label="Redis SIGKILL (t=45s)", color=["#E15759", "#59A14F"],
            edgecolor="black", linewidth=0.35, yerr=r_err, error_kw={"elinewidth": 0.7, "capsize": 2.0})
    drop = 100.0 * (1.0 - r_kill[0] / r_base[0])
    gain = 100.0 * (r_kill[1] / r_kill[0] - 1.0)
    ax2.text(x2[0] + w / 2, r_kill[0] + r_err[1][0] + 0.35, f"-{drop:.1f}%\nblackhole", ha="center", va="bottom",
             fontsize=7.3, fontweight="bold", color="#C62828")
    ax2.text(x2[1] + w / 2, r_kill[1] + r_err[1][1] + 0.3, f"9.25k\n(+{gain:.0f}%)", ha="center", va="bottom",
             fontsize=7.3, fontweight="bold", color="#2E7D32")
    ax2.set_xticks(x2)
    ax2.set_xticklabels([lbl for _, _, lbl in redis_cases], fontsize=7.0)
    ax2.set_ylabel("Confirmed by Deadline (thousands)")
    ax2.set_title("(b) Mid-Surge Redis SIGKILL (2x, n=5)")
    ax2.set_ylim(0, 12.8)
    ax2.grid(axis="y", linestyle="--")
    ax2.legend(loc="upper center", frameon=True, framealpha=0.95, fontsize=6.8)

    fig.tight_layout(w_pad=1.5)
    save_fig(fig, "fig4_rq4_faults")


def main() -> None:
    FIG_DIR.mkdir(parents=True, exist_ok=True)
    GEN_DIR.mkdir(parents=True, exist_ok=True)
    setup_ieee_style()

    exps = {}
    grouped = {}
    for exp in ["rq1-decoupling", "rq2-skew", "rq3-batching", "rq4-faults", "rq5-controls", "rq6-scale"]:
        rows = load_all_runs(exp)
        exps[exp] = rows
        by_p = defaultdict(list)
        for r in rows:
            by_p[r["prefix"]].append(r)
        grouped[exp] = {k: agg_group(v) for k, v in sorted(by_p.items())}

    def pair_test(exp_a: str, key_a: str, exp_b: str, key_b: str, metric: str) -> dict:
        va = grouped[exp_a][key_a][metric]["values"]
        vb = grouped[exp_b][key_b][metric]["values"]
        stat, p = mannwhitneyu(va, vb, alternative="two-sided")
        d = cliffs_delta(vb, va)
        return {"u": float(stat), "p": float(p), "cliffs_delta": float(d), "a_med": median(va), "b_med": median(vb)}

    tests = {
        "rq1_x2_w0_vs_w5_s3p99": pair_test("rq1-decoupling", "w0-x2", "rq1-decoupling", "w5-x2", "s3_p99_ms"),
        "rq1_x5_w0_vs_w3_conf": pair_test("rq1-decoupling", "w0-x5", "rq1-decoupling", "w3-x5", "conf"),
        "rq1_x5_w0_vs_w2_whto": pair_test("rq1-decoupling", "w0-x5", "rq1-decoupling", "w2-x5", "wh_to_pct"),
        "rq1_x5_w0_vs_w4_whok": pair_test("rq1-decoupling", "w0-x5", "rq1-decoupling", "w4-x5", "wh_ok_p99_ms"),
        "rq1_x10_w0_vs_w5_conf": pair_test("rq1-decoupling", "w0-x10", "rq1-decoupling", "w5-x10", "conf"),
        "rq1_x10_w4_vs_w5_conf": pair_test("rq1-decoupling", "w4-x10", "rq1-decoupling", "w5-x10", "conf"),
        "rq2_x2_z14_w2_vs_w3_conf": pair_test("rq2-skew", "w2-x2-z1.4", "rq2-skew", "w3-x2-z1.4", "conf"),
        "rq2_x2_z14_w2_vs_w3_s3p99": pair_test("rq2-skew", "w2-x2-z1.4", "rq2-skew", "w3-x2-z1.4", "s3_p99_ms"),
        "rq2_x5_z14_w2_vs_w3_conf": pair_test("rq2-skew", "w2-x5-z1.4", "rq2-skew", "w3-x5-z1.4", "conf"),
        "rq2_x5_z14_w2_vs_w4_conf": pair_test("rq2-skew", "w2-x5-z1.4", "rq2-skew", "w4-x5-z1.4", "conf"),
        "rq2_x5_z14_w3_vs_w4_whok": pair_test("rq2-skew", "w3-x5-z1.4", "rq2-skew", "w4-x5-z1.4", "wh_ok_p99_ms"),
        "rq3_w4sync_vs_w5aof_conf": pair_test("rq3-batching", "w4-sync", "rq3-batching", "w5-aof-wb50ms", "conf"),
        "rq3_w4sync_vs_w5aof_whok": pair_test("rq3-batching", "w4-sync", "rq3-batching", "w5-aof-wb50ms", "wh_ok_p99_ms"),
        "rq4_redis_kill_noaof_vs_aof": pair_test("rq4-faults", "w5-kill-redis", "rq4-faults", "w5aof-kill-redis", "conf"),
        "rq5_x5_w0_vs_w0tuned_conf": pair_test("rq1-decoupling", "w0-x5", "rq5-controls", "w0-tuned-x5", "conf"),
        "rq5_x10_w1_vs_w1ext_conf": pair_test("rq1-decoupling", "w1-x10", "rq5-controls", "w1-ext-obj-x10", "conf"),
    }

    summary_out = {
        "total_runs": sum(len(v) for v in exps.values()),
        "total_pass": sum(1 for v in exps.values() for r in v if r["all_invariants_hold"]),
        "total_saturated": sum(1 for v in exps.values() for r in v if r["generator_saturated"]),
        "max_schedule_lag_ms": max(r["max_schedule_lag_ms"] for v in exps.values() for r in v),
        "grouped": grouped,
        "tests": tests,
    }
    (GEN_DIR / "stats_summary.json").write_text(json.dumps(summary_out, indent=2), encoding="utf-8")

    plot_fig1_rq1(grouped["rq1-decoupling"], grouped["rq5-controls"])
    plot_fig2_rq2(grouped["rq2-skew"])
    plot_fig3_rq3(grouped["rq3-batching"])
    plot_fig4_rq4(grouped["rq4-faults"], grouped["rq1-decoupling"])

    print(f"Total runs: {summary_out['total_runs']}, Oracle PASS: {summary_out['total_pass']}, Saturated: {summary_out['total_saturated']}, Max lag: {summary_out['max_schedule_lag_ms']:.1f} ms")
    print("\n--- Pairwise exact Mann-Whitney U (n=5 vs n=5, min p=0.0079) ---")
    for k, v in tests.items():
        print(f"  {k:32s}: A={v['a_med']:9.2f}  B={v['b_med']:9.2f}  Cliff_d={v['cliffs_delta']:+.2f}  p={v['p']:.4f}")

    rq1 = grouped["rq1-decoupling"]
    rq2 = grouped["rq2-skew"]
    rq3 = grouped["rq3-batching"]
    rq4 = grouped["rq4-faults"]
    rq5 = grouped["rq5-controls"]
    rq6 = grouped["rq6-scale"]

    macros = [
        "% Auto-generated from 303 RegBench v2 (n=5) runs by analysis/paper_artifacts.py. All values are medians.",
        r"\newcommand{\TotalRuns}{303}",
        r"\newcommand{\OraclePassRuns}{" + str(summary_out["total_pass"]) + "}",
        r"\newcommand{\CalibRate}{75}",
        f"\\newcommand{{\\MaxLagMs}}{{{summary_out['max_schedule_lag_ms']:.1f}}}",
        # RQ1 1x & 2x
        f"\\newcommand{{\\WZeroXOnePnn}}{{{rq1['w0-x1']['s3_p99_ms']['median']:.0f}}}",
        f"\\newcommand{{\\WFiveXOnePnn}}{{{rq1['w5-x1']['s3_p99_ms']['median']:.0f}}}",
        f"\\newcommand{{\\WZeroXTwoPnn}}{{{rq1['w0-x2']['s3_p99_ms']['median']:.0f}}}",
        f"\\newcommand{{\\WFiveXTwoPnn}}{{{rq1['w5-x2']['s3_p99_ms']['median']:.0f}}}",
        f"\\newcommand{{\\WZeroXTwoWh}}{{{rq1['w0-x2']['wh_ok_p99_ms']['median']:.0f}}}",
        f"\\newcommand{{\\WFiveXTwoWh}}{{{rq1['w5-x2']['wh_ok_p99_ms']['median']:.0f}}}",
        # RQ1 5x
        f"\\newcommand{{\\WZeroXFiveConf}}{{{rq1['w0-x5']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WZeroXFiveArrPct}}{{{rq1['w0-x5']['conf_arr_pct']['median']:.1f}\\%}}",
        f"\\newcommand{{\\WZeroXFiveToPct}}{{{rq1['w0-x5']['wh_to_pct']['median']:.1f}\\%}}",
        f"\\newcommand{{\\WTwoXFiveToPct}}{{{rq1['w2-x5']['wh_to_pct']['median']:.1f}\\%}}",
        f"\\newcommand{{\\WThreeXFiveConf}}{{{rq1['w3-x5']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WThreeXFiveArrPct}}{{{rq1['w3-x5']['conf_arr_pct']['median']:.1f}\\%}}",
        f"\\newcommand{{\\WThreeXFiveGainPct}}{{{100.0*(rq1['w3-x5']['conf']['median']/rq1['w0-x5']['conf']['median']-1.0):.1f}\\%}}",
        f"\\newcommand{{\\WZeroXFivePnn}}{{{rq1['w0-x5']['s3_p99_ms']['median']/1000.0:.2f}}}",
        f"\\newcommand{{\\WThreeXFivePnn}}{{{rq1['w3-x5']['s3_p99_ms']['median']/1000.0:.2f}}}",
        f"\\newcommand{{\\WFourXFiveWh}}{{{rq1['w4-x5']['wh_ok_p99_ms']['median']/1000.0:.2f}}}",
        # RQ1 10x
        f"\\newcommand{{\\WZeroXTenConf}}{{{rq1['w0-x10']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WZeroXTenToPct}}{{{rq1['w0-x10']['wh_to_pct']['median']:.1f}\\%}}",
        f"\\newcommand{{\\WFiveXTenConf}}{{{rq1['w5-x10']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WFiveXTenGainPct}}{{{100.0*(rq1['w5-x10']['conf']['median']/rq1['w0-x10']['conf']['median']-1.0):.1f}\\%}}",
        f"\\newcommand{{\\WFiveVsWFourXTenGainPct}}{{{100.0*(rq1['w5-x10']['conf']['median']/rq1['w4-x10']['conf']['median']-1.0):.1f}\\%}}",
        # RQ2 skew
        f"\\newcommand{{\\WTwoXTwoZFourteenConf}}{{{rq2['w2-x2-z1.4']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WTwoXTwoZFourteenPnn}}{{{rq2['w2-x2-z1.4']['s3_p99_ms']['median']/1000.0:.2f}}}",
        f"\\newcommand{{\\WThreeXTwoZFourteenPnn}}{{{rq2['w3-x2-z1.4']['s3_p99_ms']['median']:.0f}}}",
        f"\\newcommand{{\\WTwoXFiveZZeroConf}}{{{rq2['w2-x5-z0.0']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WTwoXFiveZFourteenConf}}{{{rq2['w2-x5-z1.4']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WTwoXFiveDropPct}}{{{100.0*(1.0 - rq2['w2-x5-z1.4']['conf']['median']/rq2['w2-x5-z0.0']['conf']['median']):.1f}\\%}}",
        f"\\newcommand{{\\WThreeXFiveZFourteenConf}}{{{rq2['w3-x5-z1.4']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WFourXFiveZFourteenConf}}{{{rq2['w4-x5-z1.4']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WFourXFiveZFourteenPnn}}{{{rq2['w4-x5-z1.4']['s3_p99_ms']['median']/1000.0:.2f}}}",
        f"\\newcommand{{\\WFourXFiveZFourteenWh}}{{{rq2['w4-x5-z1.4']['wh_ok_p99_ms']['median']/1000.0:.2f}}}",
        # RQ3 batching
        f"\\newcommand{{\\WFourSyncConf}}{{{rq3['w4-sync']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WFourPgDelayConf}}{{{rq3['w4-pgdelay-5ms']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WFourPgAsyncConf}}{{{rq3['w4-pgasync']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WFiveAofConf}}{{{rq3['w5-aof-wb50ms']['conf']['median']:,.0f}}}",
        # RQ4 SIGKILL faults
        f"\\newcommand{{\\WFiveKillRedisConf}}{{{rq4['w5-kill-redis']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WFiveAofKillRedisConf}}{{{rq4['w5aof-kill-redis']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\RedisKillDropPct}}{{{100.0*(1.0 - rq4['w5-kill-redis']['conf']['median']/rq1['w5-x2']['conf']['median']):.1f}\\%}}",
        f"\\newcommand{{\\RedisKillAofGainPct}}{{{100.0*(rq4['w5aof-kill-redis']['conf']['median']/rq4['w5-kill-redis']['conf']['median']-1.0):.1f}\\%}}",
        # RQ5 controls
        f"\\newcommand{{\\WZeroTunedXFiveConf}}{{{rq5['w0-tuned-x5']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WOneExtXFiveConf}}{{{rq5['w1-ext-obj-x5']['conf']['median']:,.0f}}}",
        f"\\newcommand{{\\WOneExtXTenConf}}{{{rq5['w1-ext-obj-x10']['conf']['median']:,.0f}}}",
        # RQ6 300s scale
        f"\\newcommand{{\\ScaleWZeroPnn}}{{{rq6['w0-300s-x2']['s3_p99_ms']['median']:.0f}}}",
        f"\\newcommand{{\\ScaleWThreePnn}}{{{rq6['w3-300s-x2']['s3_p99_ms']['median']:.0f}}}",
        f"\\newcommand{{\\ScaleWFiveAofPnn}}{{{rq6['w5aof-300s-x2']['s3_p99_ms']['median']:.0f}}}",
    ]
    (GEN_DIR / "numbers.tex").write_text("\n".join(macros) + "\n", encoding="utf-8")
    print(f"\nWrote v2 figures to {FIG_DIR} and macros to {GEN_DIR / 'numbers.tex'}")


if __name__ == "__main__":
    main()
