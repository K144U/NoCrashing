# RegBench Methodology and Settings

This document is the source of truth for the Methods section of the RegBench
paper (*Surviving Examination Registration Deadlines*). Every setting matches
`bench/designs.yaml`, `deploy/compose/*.yml`, `deploy/nginx/nginx.conf`, and
`bench/scenarios/paper.yaml`.

## 1. Equal Hardware Budget (2.0 CPUs on `SUT_CPUSET`)

Every design runs behind a request-buffering Nginx 1.27 reverse proxy
(`proxy_request_buffering on; client_max_body_size 5m;`) and receives a total
budget of **2.0 CPUs** pinned to `SUT_CPUSET` (default `0,1`). The open-loop
load generator and mock external payment gateway run in a separate container
pinned to `LOADGEN_CPUSET` (default `2-13`).

| Design | `nginx` | `objstore` | `redis` | `portal` | `postgres` | Total SUT CPUs |
|---|---:|---:|---:|---:|---:|---:|
| **W0** (Monolith baseline) | 0.20 | — | — | 0.90 | 0.90 | **2.00** |
| **W1** (+ Presigned direct uploads) | 0.20 | 0.20 | — | 0.80 | 0.80 | **2.00** |
| **W2** (+ Idempotent webhook inbox) | 0.20 | 0.20 | — | 0.80 | 0.80 | **2.00** |
| **W3** (+ Single conditional SQL seat allocation) | 0.20 | 0.20 | — | 0.80 | 0.80 | **2.00** |
| **W4** (+ Atomic Redis Lua seat reservation) | 0.20 | 0.20 | 0.25 | 0.675 | 0.675 | **2.00** |
| **W5** (+ Batched write-behind every 50 ms) | 0.20 | 0.20 | 0.25 | 0.675 | 0.675 | **2.00** |

## 2. Server and Database Configuration

- **Application server (`portal`):** Go 1.24 HTTP server, worker pool
  `MAX_WORKERS = 256`, queue limit `MAX_QUEUE = 4096` (excess rejected with
  `503`), PostgreSQL connection pool `DB_MAX_CONNS = 16`, simulated form
  validation/template CPU work `FORM_COST = 2 ms` per Stage-1 form submission.
- **PostgreSQL 16:** `max_connections = 200`, `shared_buffers = 256 MB`,
  `synchronous_commit = on` by default (standard ACID durability). In RQ3,
  `w4-pgdelay` tests PostgreSQL native group commit (`commit_delay = 5000 us`,
  `commit_siblings = 5`), and `w4-pgasync` tests `synchronous_commit = off`.
- **Redis 7.4 (`W4`, `W5`):** `--save ""`, `--appendonly no` in `W4`/`W5` and
  `--appendonly yes` (`everysec`) in `W5-aof`.

## 3. Four-Stage Registration Workload and Payment Gateway

1. **Stage 1 (`POST /api/form`):** Candidate submits personal details, category,
   and 3 distinct preferred exam cities (`choice1`, `choice2`, `choice3`).
2. **Stage 2 (Document upload, `150 KB` default matching NIFTEE 2027 photo +
   signature limits):**
   - `W0`: Client `PUT`s the 150 KB payload through Nginx to `portal`, which
     writes `/data/uploads/<sub_dir>/cand_<id>.bin`, computes SHA-256, and
     updates PostgreSQL.
   - `W1`–`W5`: Stage 1 returns a time-limited HMAC-SHA256 presigned URL
     pointing to `/objstore/upload`. The client `PUT`s the 150 KB payload
     directly to `objstore`, receives a signed 64-byte upload receipt, and posts
     the receipt to `portal` (`/api/upload-confirm`).
3. **Stage 3 (`POST /api/allocate-city`):** Portal allocates the first city with
   a remaining seat among `(choice1, choice2, choice3)`.
4. **Stage 4 (External Payment Gateway & Reconciliation):**
   - After a simulated bank/UPI delay of `1.0–2.5 s`, the gateway records an
     authoritative debit in its ledger and sends `POST /api/payment/webhook`
     with a **5 s timeout** (matching Razorpay documentation).
   - If the webhook fails or times out, the gateway retries at `2 s, 10 s, 30 s`
     (matching Cashfree's `2, 10, 30 min` retry ratios in the compressed 90 s
     surge).
   - A periodic reconciliation job (every `15 s`, plus a final post-deadline
     reconciliation pass) reconciles any remaining unconfirmed debits against
     the gateway ledger (matching the NTA NIFTEE 2027 fee reconciliation
     procedure).

## 4. Transactional Correctness Oracle (`I1`–`I4`)

At the end of every run, `internal/oracle` audits PostgreSQL, `/data/uploads/`,
and the gateway ledger:
- **I1 (`over_allocated_seats == 0`):** No exam city is assigned more candidates
  than its seat capacity.
- **I2 (`unmatched_after_reconciliation == 0`):** Every debited payment is
  matched to a `CONFIRMED` application or a `REFUND_QUEUED` record after
  reconciliation. Payments confirmed only after the deadline
  (`unconfirmed_at_deadline`) are reported separately.
- **I3 (`duplicate_or_split_applications == 0`):** Every candidate has at most
  one application and at most one unrefunded payment.
- **I4 (`missing_or_corrupted_docs == 0`):** Every confirmed application's
  on-disk document exists and matches `ExpectedDocSHA256(seed, candidate_id, size)`.
