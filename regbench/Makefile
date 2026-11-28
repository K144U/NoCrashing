.PHONY: test build smoke down

test:
	go test ./...
	python3 -m pytest -q tests

build:
	python3 bench/regb.py build

smoke: build
	python3 bench/regb.py grid bench/experiments/smoke.yaml
	python3 -m analysis.report runs/smoke

down:
	python3 bench/regb.py down --volumes
