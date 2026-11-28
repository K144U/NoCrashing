#!/usr/bin/env bash
# Runs full-duration W0 calibration and all six RegBench v2 (n=5) grids in priority order.
# Resumable: finished runs (those with load/summary.json) are skipped.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p runs

python3 bench/regb.py build

if [ ! -f runs/calibration/w0/capacity.json ]; then
    python3 bench/regb.py calibrate --design w0 --scenario bench/scenarios/paper.yaml --start 50 --step 25 --max 450
fi

python3 bench/regb.py grid bench/experiments/rq1-decoupling.yaml
python3 bench/regb.py grid bench/experiments/rq2-skew.yaml
python3 bench/regb.py grid bench/experiments/rq3-batching.yaml
python3 bench/regb.py grid bench/experiments/rq4-faults.yaml
python3 bench/regb.py grid bench/experiments/rq5-controls.yaml
python3 bench/regb.py grid bench/experiments/rq6-scale.yaml
