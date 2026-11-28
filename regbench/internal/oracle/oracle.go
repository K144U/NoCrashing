// Package oracle audits the PostgreSQL database, the uploaded document files,
// and the external payment gateway ledger at the end of a RegBench run to
// verify the four registration invariants (I1-I4) and compute RQ2 fairness.
package oracle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/k144u/nocrashing/regbench/internal/dataset"
	"github.com/k144u/nocrashing/regbench/internal/storage"
)

// GatewayDebit represents one authoritative bank/UPI fee debit recorded by the
// external payment gateway during a run.
type GatewayDebit struct {
	PaymentID   string `json:"payment_id"`
	EventID     string `json:"event_id"`
	CandidateID int64  `json:"candidate_id"`
	AmountINR   int    `json:"amount_inr"`
	DebitedAtMs int64  `json:"debited_at_ms"`
}

// Report holds the complete post-run audit of invariants I1-I4 and fairness.
type Report struct {
	// Invariant I1: exam-city seat capacity.
	OverAllocatedCities int `json:"over_allocated_cities"`
	OverAllocatedSeats  int `json:"over_allocated_seats"`

	// Invariant I2: payment confirmation at deadline and after reconciliation.
	TotalGatewayDebits           int `json:"total_gateway_debits"`
	ConfirmedByDeadline          int `json:"confirmed_by_deadline"`
	ConfirmedLateAfterDeadline   int `json:"confirmed_late_after_deadline"`
	UnconfirmedAtDeadline        int `json:"unconfirmed_at_deadline"`
	RefundQueuedAfterReconcile   int `json:"refund_queued_after_reconcile"`
	UnmatchedAfterReconciliation int `json:"unmatched_after_reconciliation"`

	// Invariant I3: duplicate or split applications/payments.
	DuplicateOrSplitApplications int `json:"duplicate_or_split_applications"`

	// Invariant I4: document existence and SHA-256 integrity.
	ConfirmedApplicationsChecked int `json:"confirmed_applications_checked"`
	MissingOrCorruptedDocs       int `json:"missing_or_corrupted_docs"`

	// Summary flag: true iff I1 == 0 && I2 (unmatched) == 0 && I3 == 0 && I4 == 0.
	AllInvariantsHold bool `json:"all_invariants_hold"`
}

// Audit runs the four-invariant verification against PostgreSQL, uploadDir, and
// the authoritative gateway ledger.
func Audit(ctx context.Context, pool *pgxpool.Pool, cfg dataset.Config, uploadDir string, debits []GatewayDebit, deadlineMs int64) (Report, error) {
	var rep Report
	rep.TotalGatewayDebits = len(debits)

	// 1. Check Invariant I1: count actual allocated seats per city in applications
	// against exam_cities.capacity.
	cityRows, err := pool.Query(ctx, `
		SELECT c.city_id, c.capacity,
		       COUNT(a.candidate_id) FILTER (WHERE a.status IN ('PENDING_PAYMENT', 'CONFIRMED')) AS actual_alloc
		FROM exam_cities c
		LEFT JOIN applications a ON a.allocated_city = c.city_id
		GROUP BY c.city_id, c.capacity`)
	if err != nil {
		return rep, err
	}
	for cityRows.Next() {
		var cityID, cap, actual int
		if err := cityRows.Scan(&cityID, &cap, &actual); err != nil {
			cityRows.Close()
			return rep, err
		}
		if actual > cap {
			rep.OverAllocatedCities++
			rep.OverAllocatedSeats += (actual - cap)
		}
	}
	cityRows.Close()

	// 2. Load all applications from PostgreSQL.
	type appRow struct {
		candidateID   int64
		allocatedCity int
		docSHA256     string
		docBytes      int
		status        string
		paymentID     string
		confirmedAtMs int64
	}
	apps := make(map[int64]appRow)
	appRows, err := pool.Query(ctx, `
		SELECT candidate_id,
		       COALESCE(allocated_city, 0),
		       COALESCE(doc_sha256, ''),
		       doc_bytes,
		       status,
		       COALESCE(payment_id, ''),
		       COALESCE(confirmed_at_ms, 0)
		FROM applications`)
	if err != nil {
		return rep, err
	}
	for appRows.Next() {
		var a appRow
		if err := appRows.Scan(&a.candidateID, &a.allocatedCity, &a.docSHA256, &a.docBytes, &a.status, &a.paymentID, &a.confirmedAtMs); err != nil {
			appRows.Close()
			return rep, err
		}
		if _, dup := apps[a.candidateID]; dup {
			rep.DuplicateOrSplitApplications++
		}
		apps[a.candidateID] = a
	}
	appRows.Close()

	// 3. Load all payment_events from PostgreSQL.
	payOutcomes := make(map[string]string) // payment_id -> outcome ('CONFIRMED' or 'REFUND_QUEUED')
	confirmedPaymentsPerCandidate := make(map[int64]int)
	pRows, err := pool.Query(ctx, `SELECT payment_id, candidate_id, outcome FROM payment_events`)
	if err != nil {
		return rep, err
	}
	for pRows.Next() {
		var pid, outcome string
		var cid int64
		if err := pRows.Scan(&pid, &cid, &outcome); err != nil {
			pRows.Close()
			return rep, err
		}
		payOutcomes[pid] = outcome
		if outcome == "CONFIRMED" {
			confirmedPaymentsPerCandidate[cid]++
		}
	}
	pRows.Close()

	for _, cnt := range confirmedPaymentsPerCandidate {
		if cnt > 1 {
			rep.DuplicateOrSplitApplications += (cnt - 1)
		}
	}

	// 4. Check Invariant I2 against the authoritative Gateway Ledger.
	for _, d := range debits {
		app, hasApp := apps[d.CandidateID]
		outcome := payOutcomes[d.PaymentID]

		if hasApp && app.status == "CONFIRMED" && app.paymentID == d.PaymentID {
			if deadlineMs <= 0 || (app.confirmedAtMs > 0 && app.confirmedAtMs <= deadlineMs) {
				rep.ConfirmedByDeadline++
			} else {
				rep.ConfirmedLateAfterDeadline++
				rep.UnconfirmedAtDeadline++
			}
		} else if outcome == "REFUND_QUEUED" {
			rep.RefundQueuedAfterReconcile++
			if d.DebitedAtMs <= deadlineMs || deadlineMs <= 0 {
				rep.UnconfirmedAtDeadline++
			}
		} else {
			rep.UnconfirmedAtDeadline++
			rep.UnmatchedAfterReconciliation++
		}
	}

	// 5. Check Invariant I4: every CONFIRMED application has a valid, uncorrupted
	// document matching the candidate's deterministic SHA-256 digest.
	for _, a := range apps {
		if a.status != "CONFIRMED" {
			continue
		}
		rep.ConfirmedApplicationsChecked++
		wantSHA := dataset.ExpectedDocSHA256(cfg.Seed, a.candidateID, cfg.DocBytes)
		if a.docSHA256 != wantSHA || a.docBytes != cfg.DocBytes {
			rep.MissingOrCorruptedDocs++
			continue
		}
		if uploadDir != "" {
			path := storage.DocPath(uploadDir, a.candidateID)
			raw, err := os.ReadFile(path)
			if err != nil || len(raw) != cfg.DocBytes {
				rep.MissingOrCorruptedDocs++
				continue
			}
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != wantSHA {
				rep.MissingOrCorruptedDocs++
			}
		}
	}

	rep.AllInvariantsHold = rep.OverAllocatedCities == 0 &&
		rep.OverAllocatedSeats == 0 &&
		rep.UnmatchedAfterReconciliation == 0 &&
		rep.DuplicateOrSplitApplications == 0 &&
		rep.MissingOrCorruptedDocs == 0

	return rep, nil
}

// KendallTauFirstChoice computes Kendall's rank correlation tau between
// arrival order and seat-allocation order among candidates who requested the
// same first-choice city and received it (or computes arrival-vs-choice1 grant
// priority order). For a slice of allocation timestamps (or choice ranks)
// ordered by candidate arrival time, tau = (concordant - discordant) / pairs.
func KendallTauOrder(values []int64) float64 {
	n := len(values)
	if n < 2 {
		return 1.0
	}
	// Cap to 2000 evenly spaced samples so O(n^2) stays under 2 ms.
	step := 1
	if n > 2000 {
		step = n / 2000
	}
	var sample []int64
	for i := 0; i < n; i += step {
		sample = append(sample, values[i])
	}
	m := len(sample)
	var conc, disc int64
	for i := 0; i < m; i++ {
		for j := i + 1; j < m; j++ {
			if sample[i] < sample[j] {
				conc++
			} else if sample[i] > sample[j] {
				disc++
			}
		}
	}
	if conc+disc == 0 {
		return 0
	}
	return float64(conc-disc) / float64(conc+disc)
}
