"""Write the numbers quoted in the paper's running text to paper/generated/text_numbers.tex.

python -m analysis.paper_text_numbers      (from the regbench folder)

Reads paper/generated/stats_summary.json (written by analysis.paper_artifacts), the raw
run summaries in runs/ and runs_v1_n3/, and runs/calibration/w0/capacity.json. It never
regenerates figures. Every comparison the text makes is tested here: the script stops if
a difference the text reports without a p-value is not at the smallest possible p for
5 against 5 runs (0.0079, all five values on one side).
"""
from __future__ import annotations

import itertools
import json
import sys
from pathlib import Path
from statistics import median

ROOT = Path(__file__).resolve().parent.parent
GEN = ROOT / "paper" / "generated"
MIN_P = 0.0079

summary = json.loads((GEN / "stats_summary.json").read_text(encoding="utf-8"))
G = summary["grouped"]
macros: list[str] = []
problems: list[str] = []


def grp(exp: str, key: str) -> dict:
    return G[exp][key]


def med(exp: str, key: str, metric: str) -> float:
    return grp(exp, key)[metric]["median"]


def vals(exp: str, key: str, metric: str) -> list[float]:
    return grp(exp, key)[metric]["values"]


def raw(exp: str, key: str, field: str, base: str = "runs") -> list[float]:
    out = []
    for f in sorted((ROOT / base / exp).glob(f"{key}-r*/load/summary.json")):
        s = json.loads(f.read_text(encoding="utf-8"))
        v = s.get(field, s.get("oracle", {}).get(field))
        out.append(float(v))
    return out


def ptest(a: list[float], b: list[float]) -> float:
    """Exact two-sided Mann-Whitney test by enumerating all splits of the pooled runs.

    scipy's mannwhitneyu switches to a normal approximation when values tie (for example
    when every run confirms all 9,253 candidates), which gives p-values such as 0.0075 or
    0.0097 that an exact test with 5 against 5 runs cannot produce.
    """
    pool, n1 = list(a) + list(b), len(a)

    def u(x, y):
        return sum((xi > yi) + 0.5 * (xi == yi) for xi in x for yi in y)

    centre = n1 * len(b) / 2
    obs = abs(u(a, b) - centre)
    hits = total = 0
    for idx in itertools.combinations(range(len(pool)), n1):
        x = [pool[i] for i in idx]
        y = [pool[i] for i in range(len(pool)) if i not in idx]
        total += 1
        hits += abs(u(x, y) - centre) >= obs - 1e-12
    return hits / total


def need_min(label: str, a: list[float], b: list[float]) -> None:
    """The text reports this difference without a p-value: it must be at the minimum p."""
    p = ptest(a, b)
    status = "ok" if p <= MIN_P + 1e-4 else "NOT AT MIN P"
    print(f"  test {label:46s} p={p:.4f} {status}")
    if status != "ok":
        problems.append(f"{label}: p={p:.4f}")


def m(name: str, value: str) -> None:
    macros.append(f"\\newcommand{{\\{name}}}{{{value}}}")


def pct(x: float, nd: int = 1) -> str:
    return f"{x:.{nd}f}\\%"


def n0(x: float) -> str:
    return f"{x:,.0f}"


calib = json.loads((ROOT / "runs" / "calibration" / "w0" / "capacity.json").read_text(encoding="utf-8"))
rate = calib["capacity_candidates_per_s"]
steps = {s["rate"]: s for s in calib["steps"]}
assert steps[rate]["pass"] and not steps[max(steps)]["pass"]
rates = sorted(steps)
m("CalibStep", str(rates[1] - rates[0]))
m("CalibLowRate", str(min(steps)))
m("CalibLowPnn", f"{steps[min(steps)]['stage3_p99_ms']:.0f}")
m("CalibPassPnn", f"{steps[rate]['stage3_p99_ms']:.0f}")
m("CalibFailRate", str(max(steps)))
m("CalibFailPnn", n0(steps[max(steps)]["stage3_p99_ms"]))
m("XFiveRate", str(5 * rate))
m("XTenRate", str(10 * rate))

R1, R2, R3, R4, R5, R6 = "rq1-decoupling", "rq2-skew", "rq3-batching", "rq4-faults", "rq5-controls", "rq6-scale"
for mult, key in ((1, "XOne"), (2, "XTwo"), (5, "XFive"), (10, "XTen")):
    m(f"{key}Arr", n0(grp(R1, f"w0-x{mult}")["arrived"]))

print("RQ1")
m("WTwoXFiveConf", n0(med(R1, "w2-x5", "conf")))
m("WZeroXFiveDebPct", pct(med(R1, "w0-x5", "conf_deb_pct")))
m("RqOneXTwoP", f"{ptest(vals(R1, 'w0-x2', 's3_p99_ms'), vals(R1, 'w5-x2', 's3_p99_ms')):.2f}")
# Larger pools (W0-tuned) at 5x
w0, w0t = med(R1, "w0-x5", "conf"), med(R5, "w0-tuned-x5", "conf")
m("WZeroTunedDropPct", pct(100 * (1 - w0t / w0)))
need_min("W0 vs W0-tuned confirmed 5x", vals(R1, "w0-x5", "conf"), vals(R5, "w0-tuned-x5", "conf"))
s1, s1t = raw(R1, "w0-x5", "stage1_ok"), raw(R5, "w0-tuned-x5", "stage1_ok")
m("WZeroXFiveSOneOk", n0(median(s1)))
m("WZeroTunedXFiveSOneOk", n0(median(s1t)))
need_min("W0 vs W0-tuned forms completed 5x", s1, s1t)
m("WZeroTunedXFivePnn", f"{med(R5, 'w0-tuned-x5', 's3_p99_ms') / 1000:.2f}")
m("WZeroTunedPnnP", f"{ptest(vals(R1, 'w0-x5', 's3_p99_ms'), vals(R5, 'w0-tuned-x5', 's3_p99_ms')):.4f}")
# Webhook inbox
m("WTwoToRatio", f"{med(R1, 'w0-x5', 'wh_to_pct') / med(R1, 'w2-x5', 'wh_to_pct'):.1f}")
need_min("W0 vs W2 webhook timeouts 5x", vals(R1, "w0-x5", "wh_to_pct"), vals(R1, "w2-x5", "wh_to_pct"))
# W3 and W4 at 5x
need_min("W0 vs W3 confirmed 5x", vals(R1, "w0-x5", "conf"), vals(R1, "w3-x5", "conf"))
# W3 has the lowest median CPU per confirmation at 5x, but not significantly: the text makes no CPU claim.
m("WFourXFiveDebPct", pct(med(R1, "w4-x5", "conf_deb_pct")))
m("WZeroXFiveWh", f"{med(R1, 'w0-x5', 'wh_ok_p99_ms') / 1000:.2f}")
need_min("W0 vs W4 webhook OK p99 5x", vals(R1, "w0-x5", "wh_ok_p99_ms"), vals(R1, "w4-x5", "wh_ok_p99_ms"))
# 10x
amp0 = [a / d for a, d in zip(raw(R1, "w0-x10", "webhook_total_attempts"), raw(R1, "w0-x10", "payments_debited"))]
m("WZeroXTenAmp", f"{median(amp0):.2f}")
need_min("W0 vs W5 confirmed 10x", vals(R1, "w0-x10", "conf"), vals(R1, "w5-x10", "conf"))
need_min("W4 vs W5 confirmed 10x", vals(R1, "w4-x10", "conf"), vals(R1, "w5-x10", "conf"))
# W5 has the highest median at 10x, but W3 overlaps it: the text gives this p-value.
m("WThreeXTenConf", n0(med(R1, "w3-x10", "conf")))
m("WThreeFiveXTenP", f"{ptest(vals(R1, 'w3-x10', 'conf'), vals(R1, 'w5-x10', 'conf')):.2f}")
bad = sorted(int(x) for x in raw(R1, "w5-x10", "missing_or_corrupted_docs") if x > 0)
m("WFiveXTenBadRuns", str(len(bad)))
m("WFiveXTenBadLo", str(bad[0]))
m("WFiveXTenBadHi", str(bad[-1]))
m("WFourXTenConf", n0(med(R1, "w4-x10", "conf")))
m("WFourXTenCpu", f"{med(R1, 'w4-x10', 'cpu_per_1k'):.2f}")
m("WFiveXTenCpu", f"{med(R1, 'w5-x10', 'cpu_per_1k'):.2f}")
need_min("W4 vs W5 CPU per 1k 10x", vals(R1, "w4-x10", "cpu_per_1k"), vals(R1, "w5-x10", "cpu_per_1k"))
# External object store control
for mult, key in ((5, "Five"), (10, "Ten")):
    a, b = med(R1, f"w1-x{mult}", "conf"), med(R5, f"w1-ext-obj-x{mult}", "conf")
    m(f"WOneExtX{key}GainPct", pct(100 * (b / a - 1)))
    m(f"WOneExtX{key}P", f"{ptest(vals(R1, f'w1-x{mult}', 'conf'), vals(R5, f'w1-ext-obj-x{mult}', 'conf')):.2f}")
gaps = []
for mult in (5, 10):
    ext = med(R5, f"w1-ext-obj-x{mult}", "conf")
    for d in ("w3", "w5"):
        gaps.append(100 * (med(R1, f"{d}-x{mult}", "conf") / ext - 1))
        need_min(f"{d} vs W1-ext confirmed {mult}x", vals(R1, f"{d}-x{mult}", "conf"), vals(R5, f"w1-ext-obj-x{mult}", "conf"))
m("WOneExtGapLo", pct(min(gaps), 0))
m("WOneExtGapHi", pct(max(gaps), 0))

print("RQ2")
m("WThreeXFiveZZeroConf", n0(med(R2, "w3-x5-z0.0", "conf")))
m("WFourXFiveZZeroConf", n0(med(R2, "w4-x5-z0.0", "conf")))
need_min("W2 vs W3 confirmed 5x z0.0", vals(R2, "w2-x5-z0.0", "conf"), vals(R2, "w3-x5-z0.0", "conf"))
need_min("W2 vs W4 confirmed 5x z0.0", vals(R2, "w2-x5-z0.0", "conf"), vals(R2, "w4-x5-z0.0", "conf"))
need_min("W2 z0.0 vs z1.4 confirmed 5x", vals(R2, "w2-x5-z0.0", "conf"), vals(R2, "w2-x5-z1.4", "conf"))
m("WTwoXFiveZZeroCpu", f"{med(R2, 'w2-x5-z0.0', 'cpu_per_1k'):.2f}")
m("WTwoXFiveZFourteenCpu", f"{med(R2, 'w2-x5-z1.4', 'cpu_per_1k'):.2f}")
x2_full = med(R2, "w2-x2-z0.8", "conf")
m("WTwoXTwoSkewDropPct", pct(100 * (1 - med(R2, "w2-x2-z1.4", "conf") / x2_full)))
m("WTwoXTwoZEightPnn", f"{med(R2, 'w2-x2-z0.8', 's3_p99_ms'):.0f}")
p_x2 = ptest(vals(R2, "w2-x2-z0.8", "conf"), vals(R2, "w2-x2-z1.4", "conf"))
m("WTwoXTwoSkewP", f"{p_x2:.4f}")
# The text states these three without a p-value, so they must be at the minimum.
need_min("W2 z0.8 vs z1.4 confirmed 2x", vals(R2, "w2-x2-z0.8", "conf"), vals(R2, "w2-x2-z1.4", "conf"))
z14 = med(R2, "w2-x5-z1.4", "conf")
r3, r4 = med(R2, "w3-x5-z1.4", "conf") / z14, med(R2, "w4-x5-z1.4", "conf") / z14
m("SkewRatioThree", f"{r3:.2f}")
m("SkewRatioFour", f"{r4:.2f}")
m("SkewRatioLo", f"{min(r3, r4):.1f}")
m("SkewRatioHi", f"{max(r3, r4):.1f}")
over = [100 - med(R2, f"{d}-x5-z1.4", "first_choice_pct") for d in ("w3", "w4")]
m("OverflowLo", pct(min(over), 0))
m("OverflowHi", pct(max(over), 0))
m("SkewTau", f"{min(med(R2, f'{d}-x5-z1.4', 'tau') for d in ('w3', 'w4')):.3f}")
m("WThreeVsWTwoXTwoPnnRatio", f"{med(R2, 'w2-x2-z1.4', 's3_p99_ms') / med(R2, 'w3-x2-z1.4', 's3_p99_ms'):.0f}")
need_min("W2 vs W3 Stage-3 p99 2x z1.4", vals(R2, "w2-x2-z1.4", "s3_p99_ms"), vals(R2, "w3-x2-z1.4", "s3_p99_ms"))
m("WThreeXFiveZFourteenDebPct", pct(med(R2, "w3-x5-z1.4", "conf_deb_pct")))
need_min("W3 vs W4 confirmed of debited 5x z1.4", vals(R2, "w3-x5-z1.4", "conf_deb_pct"), vals(R2, "w4-x5-z1.4", "conf_deb_pct"))
m("WThreeXFiveZFourteenWh", f"{med(R2, 'w3-x5-z1.4', 'wh_ok_p99_ms') / 1000:.2f}")
m("WFourVsWThreeWhRatio", f"{med(R2, 'w3-x5-z1.4', 'wh_ok_p99_ms') / med(R2, 'w4-x5-z1.4', 'wh_ok_p99_ms'):.1f}")
need_min("W3 vs W4 webhook OK p99 5x z1.4", vals(R2, "w3-x5-z1.4", "wh_ok_p99_ms"), vals(R2, "w4-x5-z1.4", "wh_ok_p99_ms"))

print("RQ3")
m("WFiveWbFiftyConf", n0(med(R3, "w5-wb50ms", "conf")))
m("WFiveXFiveConf", n0(med(R1, "w5-x5", "conf")))
m("WFiveRepeatDiffPct", pct(100 * abs(1 - med(R3, "w5-wb50ms", "conf") / med(R1, "w5-x5", "conf"))))
m("WFiveAofVsSyncGainPct", pct(100 * (med(R3, "w5-aof-wb50ms", "conf") / med(R3, "w4-sync", "conf") - 1)))
m("RqThreeAofSyncP", f"{ptest(vals(R3, 'w4-sync', 'conf'), vals(R3, 'w5-aof-wb50ms', 'conf')):.4f}")
m("RqThreeDelayAofConfP", f"{ptest(vals(R3, 'w4-pgdelay-5ms', 'conf'), vals(R3, 'w5-aof-wb50ms', 'conf')):.2f}")
m("WFourPgDelayCpu", f"{med(R3, 'w4-pgdelay-5ms', 'cpu_per_1k'):.2f}")
m("WFiveAofCpu", f"{med(R3, 'w5-aof-wb50ms', 'cpu_per_1k'):.2f}")
m("WFourPgDelayWh", f"{med(R3, 'w4-pgdelay-5ms', 'wh_ok_p99_ms') / 1000:.2f}")
m("WFiveAofWh", f"{med(R3, 'w5-aof-wb50ms', 'wh_ok_p99_ms') / 1000:.2f}")
m("WFiveAofDebPct", pct(med(R3, "w5-aof-wb50ms", "conf_deb_pct")))
m("WFourPgDelayDebPct", pct(med(R3, "w4-pgdelay-5ms", "conf_deb_pct")))
late = raw(R3, "w4-pgdelay-5ms", "unconfirmed_at_deadline")
deb = raw(R3, "w4-pgdelay-5ms", "payments_debited")
m("WFourPgDelayAllPaidRuns", str(sum(1 for x in late if x == 0)))
m("WFourPgDelayLate", n0(max(late)))
m("WFourPgDelayLateOf", n0(deb[late.index(max(late))]))
need_min("W4-pgdelay vs W5-AOF webhook OK p99", vals(R3, "w4-pgdelay-5ms", "wh_ok_p99_ms"), vals(R3, "w5-aof-wb50ms", "wh_ok_p99_ms"))
m("RqThreeDelayAofDebP", f"{ptest(vals(R3, 'w4-pgdelay-5ms', 'conf_deb_pct'), vals(R3, 'w5-aof-wb50ms', 'conf_deb_pct')):.4f}")
need_min("W4-pgdelay vs W5-AOF confirmed of debited", vals(R3, "w4-pgdelay-5ms", "conf_deb_pct"), vals(R3, "w5-aof-wb50ms", "conf_deb_pct"))
# Earlier n=3 prototype (runs_v1_n3)
proto = json.loads((ROOT / "runs_v1_n3" / "rq3-batching" / "w5-wb50ms-r3" / "load" / "summary.json").read_text(encoding="utf-8"))
o = proto["oracle"]
m("ProtoMissing", str(o["missing_or_corrupted_docs"]))
m("ProtoChecked", n0(o["confirmed_applications_checked"]))
m("ProtoMissingPct", pct(100 * o["missing_or_corrupted_docs"] / o["confirmed_applications_checked"], 2))
m("ProtoXOneWh", f"{median(raw('rq1-decoupling', 'w5-x1', 'webhook_p99_ms', base='runs_v1_n3')) / 1000:.2f}")
m("WFiveXOneWh", f"{med(R1, 'w5-x1', 'wh_ok_p99_ms'):.0f}")

print("RQ4")
kills = [med(R4, f"{d}-kill-portal", "conf") for d in ("w0", "w2", "w4", "w5")]
arr2 = grp(R4, "w0-kill-portal")["arrived"]
m("PortalKillMin", n0(min(kills)))
m("PortalKillMax", n0(max(kills)))
m("PortalKillMaxLossPct", pct(100 * (1 - min(kills) / arr2)))
m("WFiveKillPortalPnn", f"{med(R4, 'w5-kill-portal', 's3_p99_ms'):.0f}")
m("WZeroKillPortalPnn", f"{med(R4, 'w0-kill-portal', 's3_p99_ms'):.0f}")
need_min("W0 vs W5 Stage-3 p99 after portal kill", vals(R4, "w0-kill-portal", "s3_p99_ms"), vals(R4, "w5-kill-portal", "s3_p99_ms"))
m("RedisKillCpu", f"{med(R4, 'w5-kill-redis', 'cpu_per_1k'):.2f}")
m("RedisKillP", f"{ptest(vals(R4, 'w5-kill-redis', 'conf'), vals(R4, 'w5aof-kill-redis', 'conf')):.4f}")
need_min("W5 vs W5-AOF confirmed after Redis kill", vals(R4, "w5-kill-redis", "conf"), vals(R4, "w5aof-kill-redis", "conf"))
aof_conf = raw(R4, "w5aof-kill-redis", "confirmed_by_deadline")
aof_arr = raw(R4, "w5aof-kill-redis", "candidates_arrived")
m("WFiveAofKillAllRuns", str(sum(1 for c, a in zip(aof_conf, aof_arr) if c == a)))
m("WFiveAofKillLate", n0(max(a - c for c, a in zip(aof_conf, aof_arr))))
assert max(raw(R4, "w5aof-kill-redis", "confirmed_late_after_deadline")) == max(a - c for c, a in zip(aof_conf, aof_arr))

print("RQ6")
m("ScaleArr", n0(grp(R6, "w0-300s-x2")["arrived"]))
for d, key in (("w0", "WZero"), ("w3", "WThree"), ("w5aof", "WFiveAof")):
    m(f"Scale{key}Wh", f"{med(R6, f'{d}-300s-x2', 'wh_ok_p99_ms'):.0f}")
m("WThreeXTwoPnn", f"{med(R1, 'w3-x2', 's3_p99_ms'):.0f}")
m("WThreeXTwoWh", f"{med(R1, 'w3-x2', 'wh_ok_p99_ms'):.0f}")
# At 90 s and 2x, W0 and W3 cannot be told apart: the text gives both p-values.
m("RqSixWhP", f"{ptest(vals(R1, 'w0-x2', 'wh_ok_p99_ms'), vals(R1, 'w3-x2', 'wh_ok_p99_ms')):.2f}")
m("RqSixPnnP", f"{ptest(vals(R1, 'w0-x2', 's3_p99_ms'), vals(R1, 'w3-x2', 's3_p99_ms')):.2f}")
need_min("W5 no fault vs Redis kill confirmed 2x", vals(R1, "w5-x2", "conf"), vals(R4, "w5-kill-redis", "conf"))

GEN.joinpath("text_numbers.tex").write_text(
    "% Auto-generated by analysis/paper_text_numbers.py from stats_summary.json and the raw runs.\n"
    + "\n".join(macros) + "\n", encoding="utf-8")
print(f"wrote {len(macros)} macros to {GEN / 'text_numbers.tex'}")
if problems:
    print("PROBLEMS (differences the text states without a p-value):")
    for p in problems:
        print("  ", p)
    sys.exit(1)
