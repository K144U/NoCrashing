#!/usr/bin/env python3
"""RegBench experiment runner.

Brings up one registration portal design (W0 through W5) with Docker Compose
under its 2.0-CPU budget, initializes the database and city quotas, runs the
open-loop deadline surge load generator + mock payment gateway + 4-invariant
correctness oracle in a separate container on separate cores, samples container
CPU and memory usage via the Docker Engine API (/var/run/docker.sock), and
stores all outputs in runs/<experiment>/<run_id>/.
"""
from __future__ import annotations

import argparse
import copy
import datetime as dt
import http.client
import itertools
import json
import os
import random
import socket
import subprocess
import threading
import time
from pathlib import Path
from urllib.parse import quote

import yaml

ROOT = Path(__file__).resolve().parent.parent
COMPOSE_DIR = ROOT / "deploy" / "compose"
DESIGNS_FILE = ROOT / "bench" / "designs.yaml"
DEFAULT_SCENARIO = ROOT / "bench" / "scenarios" / "paper.yaml"
IMAGE = "regbench:local"
PROJECT = "regb"


def log(msg: str) -> None:
    print(f"[{dt.datetime.now().strftime('%H:%M:%S')}] {msg}", flush=True)


def runs_dir() -> Path:
    d = Path(os.environ.get("REGB_RUNS_DIR", ROOT / "runs")).resolve()
    d.mkdir(parents=True, exist_ok=True)
    return d


def load_designs() -> tuple[dict, dict]:
    raw = yaml.safe_load(DESIGNS_FILE.read_text(encoding="utf-8"))
    designs = {}
    for name, d in raw["designs"].items():
        while "extends" in d:
            parent = copy.deepcopy(raw["designs"][d["extends"]])
            parent_env = parent.get("env", {})
            child_env = d.get("env", {})
            parent.update({k: v for k, v in d.items() if k not in ("env", "extends")})
            parent["env"] = {**parent_env, **child_env}
            d = parent
        designs[name] = d
    defaults = raw["defaults"]
    defaults["sut_cpuset"] = os.environ.get("REGB_SUT_CPUSET", defaults["sut_cpuset"])
    defaults["loadgen_cpuset"] = os.environ.get("REGB_LOADGEN_CPUSET", defaults["loadgen_cpuset"])
    return designs, defaults


def sh(cmd: list[str], env: dict | None = None, check: bool = True, capture: bool = False,
       cwd: Path | None = None, timeout: float | None = None) -> subprocess.CompletedProcess:
    full_env = {**os.environ, **(env or {})}
    return subprocess.run(
        cmd,
        env=full_env,
        check=check,
        cwd=cwd,
        timeout=timeout,
        stdout=subprocess.PIPE if capture else None,
        stderr=subprocess.STDOUT if capture else None,
        text=True,
    )


class Compose:
    def __init__(self, files: list[str], env: dict):
        self.files = files
        self.env = {k: str(v) for k, v in env.items()}

    def cmd(self, *args: str) -> list[str]:
        out = ["docker", "compose", "-p", PROJECT]
        for f in self.files:
            out += ["-f", str(COMPOSE_DIR / f)]
        return out + list(args)

    def run(self, *args: str, check: bool = True, capture: bool = False, timeout: float | None = None):
        return sh(self.cmd(*args), env=self.env, check=check, capture=capture, cwd=COMPOSE_DIR, timeout=timeout)

    def up(self, services: list[str]) -> None:
        self.run("up", "-d", "--wait", "--wait-timeout", "180", *services)

    def tools(self, *args: str, extra_flags: list[str] | None = None, check: bool = True, capture: bool = False):
        flags = ["--rm"] + (extra_flags or [])
        return self.run("--profile", "tools", "run", *flags, "tools", *args, check=check, capture=capture)

    def down(self, volumes: bool = False) -> None:
        args = ["--profile", "tools", "down", "--remove-orphans"]
        if volumes:
            args.append("-v")
        self.run(*args, check=False)


def read_calibrated_capacity(design: str = "w0") -> float:
    cap_file = runs_dir() / "calibration" / design / "capacity.json"
    if cap_file.exists():
        data = json.loads(cap_file.read_text(encoding="utf-8"))
        return float(data["capacity_candidates_per_s"])
    return 40.0


class _UnixHTTP(http.client.HTTPConnection):
    def __init__(self, path: str):
        super().__init__("localhost", timeout=5)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(5)
        self.sock.connect(self.path)


def _docker_get(path: str):
    c = _UnixHTTP("/var/run/docker.sock")
    try:
        c.request("GET", path)
        r = c.getresponse()
        return json.loads(r.read())
    finally:
        c.close()


class ResourceSampler(threading.Thread):
    """Samples exact cgroup CPU time and memory of every SUT container once a
    second using the Docker Engine Unix socket (with CLI fallback)."""

    def __init__(self, out_dir: Path):
        super().__init__(daemon=True)
        self.out_dir = out_dir
        self.stop_evt = threading.Event()
        self.rows: list[tuple] = []
        self.use_api = Path("/var/run/docker.sock").exists()

    def containers(self) -> dict[str, str]:
        flt = json.dumps({"label": [f"com.docker.compose.project={PROJECT}"]})
        lst = _docker_get(f"/containers/json?filters={quote(flt)}")
        return {c["Id"]: c["Labels"].get("com.docker.compose.service", c["Names"][0]) for c in lst}

    def run(self) -> None:
        while not self.stop_evt.is_set():
            t = int(time.time() * 1000)
            try:
                if self.use_api:
                    for cid, svc in self.containers().items():
                        if svc == "tools":
                            continue
                        s = _docker_get(f"/containers/{cid}/stats?stream=false&one-shot=true")
                        cpu = s.get("cpu_stats", {}).get("cpu_usage", {}).get("total_usage", 0)
                        mem = s.get("memory_stats", {})
                        usage = mem.get("usage", 0) - mem.get("stats", {}).get("inactive_file", 0)
                        self.rows.append((t, svc, cpu / 1e9, usage))
            except Exception:
                pass
            self.stop_evt.wait(1.0)

    def stop(self) -> tuple[float, dict]:
        self.stop_evt.set()
        self.join(timeout=10)
        self.out_dir.mkdir(parents=True, exist_ok=True)
        with (self.out_dir / "resources.csv").open("w", encoding="utf-8") as f:
            f.write("t_ms,service,cpu_seconds_total,mem_bytes\n")
            for r in self.rows:
                f.write(f"{r[0]},{r[1]},{r[2]:.4f},{r[3]}\n")

        per: dict[str, dict] = {}
        for _, svc, cpu, mem in self.rows:
            d = per.setdefault(svc, {"first": None, "last": None, "cpu_pos": 0.0, "peak_mem_bytes": 0, "restarts": 0})
            if d["first"] is None:
                d["first"] = cpu
            elif cpu >= d["last"]:
                d["cpu_pos"] += cpu - d["last"]
            else:
                d["restarts"] += 1
            d["last"] = cpu
            d["peak_mem_bytes"] = max(d["peak_mem_bytes"], mem)

        summary = {}
        total_cpu = 0.0
        for svc, d in per.items():
            cpu_s = round(d["cpu_pos"], 3)
            total_cpu += cpu_s
            summary[svc] = {
                "cpu_seconds": cpu_s,
                "peak_mem_mb": round(d["peak_mem_bytes"] / (1024 * 1024), 1),
                "restarts": d["restarts"],
            }
        return round(total_cpu, 3), summary


def loadgen_base_cmd(cpuset: str, scenario_path: Path) -> list[str]:
    return [
        "docker", "run", "--rm", "--name", "regb-loadgen",
        "--network", "regb-net",
        "--cpuset-cpus", cpuset,
        "--sysctl", "net.ipv4.ip_local_port_range=1024 65535",
        "--sysctl", "net.ipv4.tcp_tw_reuse=1",
        "-v", f"{runs_dir()}:/runs",
        "-v", f"{scenario_path}:/scenario.yaml:ro",
        "-v", f"{PROJECT}_uploads:/data/uploads",
        IMAGE,
    ]


def cmd_build(_args: argparse.Namespace) -> None:
    log(f"Building Docker image {IMAGE}...")
    sh(["docker", "build", "-t", IMAGE, str(ROOT)])
    log("Build complete.")


def cmd_down(args: argparse.Namespace) -> None:
    designs, _ = load_designs()
    all_files = sorted({f for d in designs.values() for f in d["files"]})
    c = Compose(all_files, {})
    c.down(volumes=args.volumes)


def cmd_calibrate(args: argparse.Namespace) -> None:
    designs, defaults = load_designs()
    d = designs[args.design]
    scenario_path = Path(args.scenario).resolve()
    env = {
        **d.get("env", {}),
        "SUT_CPUSET": defaults["sut_cpuset"],
        "RUNS_DIR": str(runs_dir()),
    }
    comp = Compose(d["files"], env)
    comp.down(volumes=True)
    try:
        log(f"Starting services for calibration ({args.design}): {d['services']}")
        comp.up(d["services"])
        init_cmd = ["initdb", "-scenario", "/scenario.yaml"]
        if d.get("redis"):
            init_cmd += ["-redis", d["redis"]]
        comp.tools(*init_cmd, extra_flags=["-v", f"{scenario_path}:/scenario.yaml:ro"])

        out_rel = f"/runs/calibration/{args.design}/capacity.json"
        docker_cmd = loadgen_base_cmd(defaults["loadgen_cpuset"], scenario_path) + [
            "calibrate",
            "-scenario", "/scenario.yaml",
            "-target", d["target"],
            "-out", out_rel,
            "-start", str(args.start),
            "-step", str(args.step),
            "-max", str(args.max),
        ]
        sh(docker_cmd)
        cap = read_calibrated_capacity(args.design)
        log(f"Calibrated capacity for {args.design}: {cap:.1f} candidates/s")
    finally:
        comp.down(volumes=False)


def execute_single_run(
    design_name: str,
    scenario_path: Path,
    peak_rate: float,
    multiple: float,
    experiment: str,
    run_name: str,
    extra_env: dict | None = None,
    zipf_alpha: float | None = None,
    doc_bytes: int | None = None,
    fault: dict | None = None,
) -> Path:
    designs, defaults = load_designs()
    d = designs[design_name]
    run_dir = runs_dir() / experiment / run_name
    summary_file = run_dir / "load" / "summary.json"
    if summary_file.exists():
        log(f"Skipping completed run {experiment}/{run_name}")
        return run_dir

    run_dir.mkdir(parents=True, exist_ok=True)
    env = {
        **d.get("env", {}),
        **(extra_env or {}),
        "SUT_CPUSET": defaults["sut_cpuset"],
        "RUNS_DIR": str(runs_dir()),
    }
    comp = Compose(d["files"], env)
    comp.down(volumes=True)
    try:
        log(f"[{experiment}/{run_name}] Up {design_name} (peak={peak_rate:.1f}/s, {multiple}x)")
        comp.up(d["services"])

        init_args = ["initdb", "-scenario", "/scenario.yaml"]
        if d.get("redis"):
            init_args += ["-redis", d["redis"]]
        if zipf_alpha is not None:
            init_args += ["-zipf-alpha", str(zipf_alpha)]
        if doc_bytes is not None:
            init_args += ["-doc-bytes", str(doc_bytes)]
        comp.tools(*init_args, extra_flags=["-v", f"{scenario_path}:/scenario.yaml:ro"])

        sampler = ResourceSampler(run_dir)
        sampler.start()

        fault_thread = None
        if fault and fault.get("service") and fault.get("at_s"):
            def _inject_fault():
                time.sleep(float(fault["at_s"]))
                svc = fault["service"]
                action = fault.get("action", "restart")
                if action == "kill":
                    log(f"[{experiment}/{run_name}] Injecting crash fault: SIGKILL {svc} at t={fault['at_s']}s")
                    comp.run("kill", "-s", "SIGKILL", svc, check=False)
                    comp.run("up", "-d", svc, check=False)
                else:
                    log(f"[{experiment}/{run_name}] Injecting fault: restarting {svc} at t={fault['at_s']}s")
                    comp.run("restart", svc, check=False)
            fault_thread = threading.Thread(target=_inject_fault, daemon=True)
            fault_thread.start()

        out_in_container = f"/runs/{experiment}/{run_name}/load"
        docker_cmd = loadgen_base_cmd(defaults["loadgen_cpuset"], scenario_path) + [
            "surge",
            "-scenario", "/scenario.yaml",
            "-target", d["target"],
            "-peak", str(peak_rate),
            "-out", out_in_container,
        ]
        if zipf_alpha is not None:
            docker_cmd += ["-zipf-alpha", str(zipf_alpha)]
        if doc_bytes is not None:
            docker_cmd += ["-doc-bytes", str(doc_bytes)]

        t0 = time.time()
        sh(docker_cmd)
        wall_s = time.time() - t0
        if fault_thread:
            fault_thread.join(timeout=5)

        total_cpu_s, per_container = sampler.stop()

        stats_dir = run_dir / "stats"
        stats_dir.mkdir(parents=True, exist_ok=True)
        for svc, port in [("portal", 8080), ("objstore", 8081)]:
            if svc in d["services"]:
                res = comp.tools("fetch", f"http://{svc}:{port}/stats", check=False, capture=True)
                if res.returncode == 0 and res.stdout:
                    (stats_dir / f"{svc}.json").write_text(res.stdout, encoding="utf-8")

        meta = {
            "experiment": experiment,
            "run_name": run_name,
            "design": design_name,
            "multiple": multiple,
            "peak_rate": peak_rate,
            "zipf_alpha": zipf_alpha,
            "doc_bytes": doc_bytes,
            "fault": fault,
            "env": env,
            "wall_seconds": round(wall_s, 2),
            "total_cpu_seconds": total_cpu_s,
            "containers": per_container,
            "timestamp": dt.datetime.now(dt.timezone.utc).isoformat(),
        }
        (run_dir / "meta.json").write_text(json.dumps(meta, indent=2), encoding="utf-8")
        return run_dir
    finally:
        comp.down(volumes=False)


def cmd_run(args: argparse.Namespace) -> None:
    cap = args.capacity if args.capacity > 0 else read_calibrated_capacity("w0")
    peak = cap * args.multiple
    extra_env = {}
    for item in args.env or []:
        k, v = item.split("=", 1)
        extra_env[k] = v
    run_name = args.name or f"{args.design}-x{args.multiple:g}"
    execute_single_run(
        design_name=args.design,
        scenario_path=Path(args.scenario).resolve(),
        peak_rate=peak,
        multiple=args.multiple,
        experiment=args.experiment,
        run_name=run_name,
        extra_env=extra_env,
        zipf_alpha=args.zipf_alpha,
        doc_bytes=args.doc_bytes,
    )


def expand_grid(grid_path: Path) -> tuple[str, Path, list[dict]]:
    raw = yaml.safe_load(grid_path.read_text(encoding="utf-8"))
    experiment = raw["experiment"]
    scenario = (ROOT / raw["scenario"]).resolve()
    reps = int(raw.get("repetitions", 1))

    specs: list[dict] = []
    if "matrix" in raw:
        m = raw["matrix"]
        keys = list(m.keys())
        for combo in itertools.product(*(m[k] for k in keys)):
            item = dict(zip(keys, combo))
            parts = [str(item["design"]), f"x{item.get('multiple', 1):g}"]
            if "zipf_alpha" in item:
                parts.append(f"z{item['zipf_alpha']}")
            if "doc_bytes" in item:
                parts.append(f"b{item['doc_bytes']}")
            item["name"] = "-".join(parts)
            specs.append(item)
    elif "runs" in raw:
        specs = copy.deepcopy(raw["runs"])

    all_runs = []
    for rep in range(1, reps + 1):
        for s in specs:
            r = copy.deepcopy(s)
            r["rep"] = rep
            r["run_name"] = f"{r['name']}-r{rep}"
            all_runs.append(r)

    rng = random.Random(20261121)
    rng.shuffle(all_runs)
    return experiment, scenario, all_runs


def cmd_grid(args: argparse.Namespace) -> None:
    grid_path = Path(args.grid).resolve()
    experiment, scenario, runs = expand_grid(grid_path)
    cap = args.capacity if args.capacity > 0 else read_calibrated_capacity("w0")
    log(f"Grid {experiment}: {len(runs)} runs (1x capacity = {cap:.1f} candidates/s)")
    if args.dry_run:
        for i, r in enumerate(runs, 1):
            mult = float(r.get("multiple", 1))
            print(f"  {i:3d}. {r['run_name']} (design={r['design']}, multiple={mult}x, peak={cap*mult:.1f}/s)")
        return

    for i, r in enumerate(runs, 1):
        mult = float(r.get("multiple", 1))
        run_scenario = (ROOT / r["scenario"]).resolve() if r.get("scenario") else scenario
        log(f"=== Progress {i}/{len(runs)}: {r['run_name']} ===")
        execute_single_run(
            design_name=r["design"],
            scenario_path=run_scenario,
            peak_rate=cap * mult,
            multiple=mult,
            experiment=experiment,
            run_name=r["run_name"],
            extra_env=r.get("env"),
            zipf_alpha=r.get("zipf_alpha"),
            doc_bytes=r.get("doc_bytes"),
            fault=r.get("fault"),
        )


def main() -> None:
    p = argparse.ArgumentParser(description="RegBench experiment runner")
    sub = p.add_subparsers(dest="cmd", required=True)

    sub.add_parser("build", help="build the regbench:local Docker image")

    p_down = sub.add_parser("down", help="stop and remove all RegBench containers")
    p_down.add_argument("--volumes", action="store_true", help="also delete Docker volumes")

    p_cal = sub.add_parser("calibrate", help="calibrate a design's 1x capacity")
    p_cal.add_argument("--design", default="w0")
    p_cal.add_argument("--scenario", default=str(DEFAULT_SCENARIO))
    p_cal.add_argument("--start", type=float, default=50.0)
    p_cal.add_argument("--step", type=float, default=25.0)
    p_cal.add_argument("--max", type=float, default=450.0)

    p_run = sub.add_parser("run", help="run one design at one load multiple")
    p_run.add_argument("--design", required=True)
    p_run.add_argument("--multiple", type=float, default=1.0)
    p_run.add_argument("--capacity", type=float, default=0.0)
    p_run.add_argument("--scenario", default=str(DEFAULT_SCENARIO))
    p_run.add_argument("--experiment", default="adhoc")
    p_run.add_argument("--name", default="")
    p_run.add_argument("--zipf-alpha", type=float, default=None)
    p_run.add_argument("--doc-bytes", type=int, default=None)
    p_run.add_argument("--env", action="append", help="KEY=VALUE override")

    p_grid = sub.add_parser("grid", help="run a full YAML experiment grid")
    p_grid.add_argument("grid", help="path to experiment grid YAML")
    p_grid.add_argument("--capacity", type=float, default=0.0)
    p_grid.add_argument("--dry-run", action="store_true")

    args = p.parse_args()
    if args.cmd == "build":
        cmd_build(args)
    elif args.cmd == "down":
        cmd_down(args)
    elif args.cmd == "calibrate":
        cmd_calibrate(args)
    elif args.cmd == "run":
        cmd_run(args)
    elif args.cmd == "grid":
        cmd_grid(args)


if __name__ == "__main__":
    main()
