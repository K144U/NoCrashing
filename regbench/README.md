# RegBench: Surviving Examination Registration Deadlines

RegBench is an open-source benchmark and correctness oracle for write-heavy
examination registration portals under open-loop deadline surges.

## Designs Under Test (Equal 2.0-CPU Budget)

Every design runs behind a request-buffering Nginx reverse proxy (`0.20 CPU`)
and shares the same 2.0-CPU budget across all system-under-test containers.
Each step changes **exactly one architectural element** from the previous design:

| Design | Document Upload (Stage 2) | Payment Webhook (Stage 4) | Exam-City Seat Allocation (Stage 3) | Database Persistence (Stages 1–4) |
|---|---|---|---|---|
| **W0** | Proxied through app server | Synchronous on main worker/DB pool (+ gateway retries & reconciliation) | PostgreSQL row locks (`SELECT ... FOR UPDATE`) | Per-request SQL transactions |
| **W1** | **Presigned direct upload** to object storage (`objstore`) | Same as W0 | Same as W0 | Same as W0 |
| **W2** | Presigned direct upload | **Idempotent webhook inbox** (`event_id` keyed, async drain) | Same as W0 | Same as W0 |
| **W3** | Presigned direct upload | Idempotent webhook inbox | **Single conditional SQL statement** across choices | Same as W0 |
| **W4** | Presigned direct upload | Idempotent webhook inbox | **Atomic Redis Lua script (`EVALSHA`)** | Per-request SQL transactions |
| **W5** | Presigned direct upload | Idempotent webhook inbox | Atomic Redis Lua script | **Batched write-behind** from Redis to PostgreSQL (every 50 ms) |

## Four Transactional Correctness Invariants (`internal/oracle`)

After every run, the Oracle audits PostgreSQL, `/data/uploads/`, and the
authoritative External Payment Gateway Ledger:
- **I1:** No exam city is assigned more candidates than its seat capacity.
- **I2:** After reconciliation, every debited payment is matched to a confirmed
  application or a queued refund (`unmatched_after_reconciliation == 0`), while
  payments still unconfirmed at the deadline (`unconfirmed_at_deadline`) are
  reported separately.
- **I3:** No candidate has duplicate or split applications.
- **I4:** Every confirmed application's uploaded document exists and matches the
  candidate's deterministic SHA-256 digest.

## Quick Start

```bash
pip install -r requirements.txt
python3 bench/regb.py build
python3 bench/regb.py grid bench/experiments/smoke.yaml
python3 -m analysis.report runs/smoke
```

To run all four paper experiment grids (RQ1–RQ4):

```bash
./bench/paper-run.sh
```
