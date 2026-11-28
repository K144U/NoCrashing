// Package db manages PostgreSQL persistence and the SQL seat-allocation,
// form-write, webhook-inbox, and write-behind batch operations for RegBench.
package db

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/k144u/nocrashing/regbench/internal/dataset"
)

//go:embed schema.sql
var schemaSQL string

// Application statuses.
const (
	StatusDraft          = "DRAFT"
	StatusUploaded       = "UPLOADED"
	StatusPendingPayment = "PENDING_PAYMENT"
	StatusConfirmed      = "CONFIRMED"
	StatusNoSeat         = "NO_SEAT"
)

// ErrNoSeatAvailable is returned when all three of a candidate's preferred exam
// cities have reached capacity.
var ErrNoSeatAvailable = errors.New("no seat available in candidate's preferred cities")

// Open creates a bounded pgx connection pool.
func Open(ctx context.Context, dsn string, maxConns int) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		cfg.MaxConns = int32(maxConns)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// InitSchema resets the database schema and seeds dataset_meta and exam_cities.
func InitSchema(ctx context.Context, pool *pgxpool.Pool, cfg dataset.Config) error {
	if _, err := pool.Exec(ctx, schemaSQL); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	_, err = tx.Exec(ctx,
		`INSERT INTO dataset_meta (seed, candidates, num_cities, total_seats, zipf_alpha, doc_bytes)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		int64(cfg.Seed), cfg.Candidates, cfg.NumCities, cfg.TotalSeats, cfg.ZipfAlpha, cfg.DocBytes)
	if err != nil {
		return err
	}
	for _, c := range dataset.Cities(cfg) {
		_, err := tx.Exec(ctx,
			`INSERT INTO exam_cities (city_id, city_name, capacity, allocated) VALUES ($1, $2, $3, 0)`,
			c.ID, c.Name, c.Capacity)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// UpsertForm inserts or updates a candidate's Stage-1 application form.
func UpsertForm(ctx context.Context, pool *pgxpool.Pool, c dataset.Candidate, nowMs int64) (int64, error) {
	var appID int64
	err := pool.QueryRow(ctx, `
		INSERT INTO applications (candidate_id, name, category, choice1, choice2, choice3, status, created_at_ms, updated_at_ms)
		VALUES ($1, $2, $3, $4, $5, $6, 'DRAFT', $7, $7)
		ON CONFLICT (candidate_id) DO UPDATE
		SET name = EXCLUDED.name,
		    category = EXCLUDED.category,
		    updated_at_ms = EXCLUDED.updated_at_ms
		RETURNING app_id`,
		c.ID, c.Name, c.Category, c.Choice1, c.Choice2, c.Choice3, nowMs,
	).Scan(&appID)
	return appID, err
}

// RecordUpload records a candidate's verified document digest and size (Stage 2).
func RecordUpload(ctx context.Context, pool *pgxpool.Pool, candidateID int64, sha256Hex string, docBytes int, nowMs int64) error {
	tag, err := pool.Exec(ctx, `
		UPDATE applications
		SET doc_sha256 = $2,
		    doc_bytes = $3,
		    status = CASE WHEN status = 'DRAFT' THEN 'UPLOADED' ELSE status END,
		    updated_at_ms = $4
		WHERE candidate_id = $1`,
		candidateID, sha256Hex, docBytes, nowMs)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// AllocateCityRowLock (used in W0, W1, W2) allocates the first available city
// among the candidate's three choices using explicit row locks (SELECT ... FOR UPDATE).
func AllocateCityRowLock(ctx context.Context, pool *pgxpool.Pool, candidateID int64, choices [3]int, nowMs int64) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	// Check if already allocated (idempotency on retry).
	var existing *int
	err = tx.QueryRow(ctx, `SELECT allocated_city FROM applications WHERE candidate_id = $1 FOR UPDATE`, candidateID).Scan(&existing)
	if err != nil {
		return 0, err
	}
	if existing != nil && *existing > 0 {
		return *existing, tx.Commit(ctx)
	}

	allocatedCity := 0
	for _, cityID := range choices {
		var cap, alloc int
		err := tx.QueryRow(ctx, `SELECT capacity, allocated FROM exam_cities WHERE city_id = $1 FOR UPDATE`, cityID).Scan(&cap, &alloc)
		if err != nil {
			return 0, err
		}
		if alloc < cap {
			_, err = tx.Exec(ctx, `UPDATE exam_cities SET allocated = allocated + 1 WHERE city_id = $1`, cityID)
			if err != nil {
				return 0, err
			}
			allocatedCity = cityID
			break
		}
	}

	if allocatedCity == 0 {
		_, _ = tx.Exec(ctx, `UPDATE applications SET status = 'NO_SEAT', updated_at_ms = $2 WHERE candidate_id = $1`, candidateID, nowMs)
		_ = tx.Commit(ctx)
		return 0, ErrNoSeatAvailable
	}

	_, err = tx.Exec(ctx, `
		UPDATE applications
		SET allocated_city = $2,
		    status = CASE WHEN status = 'CONFIRMED' THEN 'CONFIRMED' ELSE 'PENDING_PAYMENT' END,
		    updated_at_ms = $3
		WHERE candidate_id = $1`,
		candidateID, allocatedCity, nowMs)
	if err != nil {
		return 0, err
	}
	return allocatedCity, tx.Commit(ctx)
}

// AllocateCityConditionalSQL (used in W3) allocates a seat across the candidate's
// three choices using a single conditional SQL statement per choice without a
// prior SELECT ... FOR UPDATE round-trip.
func AllocateCityConditionalSQL(ctx context.Context, pool *pgxpool.Pool, candidateID int64, choices [3]int, nowMs int64) (int, error) {
	var allocatedCity *int
	err := pool.QueryRow(ctx, `
		WITH cur AS (
			SELECT allocated_city FROM applications WHERE candidate_id = $1
		),
		try1 AS (
			UPDATE exam_cities
			SET allocated = allocated + 1
			WHERE city_id = $2 AND allocated < capacity
			  AND EXISTS (SELECT 1 FROM cur WHERE allocated_city IS NULL)
			RETURNING city_id
		),
		try2 AS (
			UPDATE exam_cities
			SET allocated = allocated + 1
			WHERE city_id = $3 AND allocated < capacity
			  AND EXISTS (SELECT 1 FROM cur WHERE allocated_city IS NULL)
			  AND NOT EXISTS (SELECT 1 FROM try1)
			RETURNING city_id
		),
		try3 AS (
			UPDATE exam_cities
			SET allocated = allocated + 1
			WHERE city_id = $4 AND allocated < capacity
			  AND EXISTS (SELECT 1 FROM cur WHERE allocated_city IS NULL)
			  AND NOT EXISTS (SELECT 1 FROM try1)
			  AND NOT EXISTS (SELECT 1 FROM try2)
			RETURNING city_id
		),
		chosen AS (
			SELECT city_id FROM try1
			UNION ALL SELECT city_id FROM try2
			UNION ALL SELECT city_id FROM try3
			UNION ALL SELECT allocated_city AS city_id FROM cur WHERE allocated_city IS NOT NULL
			LIMIT 1
		)
		UPDATE applications a
		SET allocated_city = (SELECT city_id FROM chosen),
		    status = CASE
		        WHEN a.status = 'CONFIRMED' THEN 'CONFIRMED'
		        WHEN (SELECT city_id FROM chosen) IS NOT NULL THEN 'PENDING_PAYMENT'
		        ELSE 'NO_SEAT'
		    END,
		    updated_at_ms = $5
		WHERE a.candidate_id = $1
		RETURNING a.allocated_city`,
		candidateID, choices[0], choices[1], choices[2], nowMs,
	).Scan(&allocatedCity)
	if err != nil {
		return 0, err
	}
	if allocatedCity == nil || *allocatedCity == 0 {
		return 0, ErrNoSeatAvailable
	}
	return *allocatedCity, nil
}

// RecordAllocatedCity (used in W4 after atomic Redis Lua reservation) records the
// Redis-reserved city on the candidate's PostgreSQL row and increments exam_cities.allocated.
func RecordAllocatedCity(ctx context.Context, pool *pgxpool.Pool, candidateID int64, cityID int, nowMs int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		UPDATE applications
		SET allocated_city = $2,
		    status = CASE WHEN status = 'CONFIRMED' THEN 'CONFIRMED' ELSE 'PENDING_PAYMENT' END,
		    updated_at_ms = $3
		WHERE candidate_id = $1 AND allocated_city IS NULL`,
		candidateID, cityID, nowMs)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		if _, err := tx.Exec(ctx, `UPDATE exam_cities SET allocated = allocated + 1 WHERE city_id = $1`, cityID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ConfirmPaymentSync synchronously processes a payment confirmation (used in W0, W1,
// and by the reconciliation loop). It is idempotent by event_id and payment_id:
// if a candidate already has a CONFIRMED payment with a different payment_id,
// the duplicate payment is recorded as REFUND_QUEUED (matching NTA NIFTEE 2027 [5]).
func ConfirmPaymentSync(ctx context.Context, pool *pgxpool.Pool, eventID, paymentID string, candidateID int64, amountINR int, via string, nowMs int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var existingPayment *string
	var status string
	var allocatedCity *int
	err = tx.QueryRow(ctx, `
		SELECT status, payment_id, allocated_city
		FROM applications
		WHERE candidate_id = $1
		FOR UPDATE`, candidateID).Scan(&status, &existingPayment, &allocatedCity)
	if errors.Is(err, pgx.ErrNoRows) {
		// Application row not yet flushed or never created: queue for refund if no application exists.
		_, err = tx.Exec(ctx, `
			INSERT INTO payment_events (payment_id, event_id, candidate_id, amount_inr, outcome, via, settled_at_ms)
			VALUES ($1, $2, $3, $4, 'REFUND_QUEUED', $5, $6)
			ON CONFLICT (payment_id) DO NOTHING`,
			paymentID, eventID, candidateID, amountINR, via, nowMs)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}

	// Idempotent duplicate of the exact same payment_id.
	if existingPayment != nil && *existingPayment == paymentID {
		_, _ = tx.Exec(ctx, `
			INSERT INTO payment_events (payment_id, event_id, candidate_id, amount_inr, outcome, via, settled_at_ms)
			VALUES ($1, $2, $3, $4, 'CONFIRMED', $5, $6)
			ON CONFLICT (payment_id) DO NOTHING`,
			paymentID, eventID, candidateID, amountINR, via, nowMs)
		return tx.Commit(ctx)
	}

	// If already confirmed with a different payment_id, or no seat was allocated, queue refund.
	if status == StatusConfirmed || allocatedCity == nil || *allocatedCity == 0 {
		_, err = tx.Exec(ctx, `
			INSERT INTO payment_events (payment_id, event_id, candidate_id, amount_inr, outcome, via, settled_at_ms)
			VALUES ($1, $2, $3, $4, 'REFUND_QUEUED', $5, $6)
			ON CONFLICT (payment_id) DO NOTHING`,
			paymentID, eventID, candidateID, amountINR, via, nowMs)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}

	_, err = tx.Exec(ctx, `
		UPDATE applications
		SET status = 'CONFIRMED',
		    payment_id = $2,
		    confirmed_at_ms = COALESCE(confirmed_at_ms, $3),
		    confirmed_via = COALESCE(confirmed_via, $4),
		    updated_at_ms = $3
		WHERE candidate_id = $1`,
		candidateID, paymentID, nowMs, via)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO payment_events (payment_id, event_id, candidate_id, amount_inr, outcome, via, settled_at_ms)
		VALUES ($1, $2, $3, $4, 'CONFIRMED', $5, $6)
		ON CONFLICT (payment_id) DO NOTHING`,
		paymentID, eventID, candidateID, amountINR, via, nowMs)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// EnqueueWebhookInbox (used in W2, W3, W4) stores a payment callback once in
// webhook_inbox keyed by event_id and returns immediately.
func EnqueueWebhookInbox(ctx context.Context, pool *pgxpool.Pool, eventID, paymentID string, candidateID int64, amountINR int, nowMs int64) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO webhook_inbox (event_id, payment_id, candidate_id, amount_inr, received_at_ms, processed)
		VALUES ($1, $2, $3, $4, $5, false)
		ON CONFLICT (event_id) DO NOTHING`,
		eventID, paymentID, candidateID, amountINR, nowMs)
	return err
}

// ProcessWebhookInboxBatch claims up to limit unprocessed webhook_inbox rows
// and reconciles the entire batch into applications and payment_events inside
// ONE PostgreSQL transaction (set-based SQL instead of 2 transactions per row).
func ProcessWebhookInboxBatch(ctx context.Context, pool *pgxpool.Pool, limit int) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	nowMs := time.Now().UnixMilli()
	var processed int
	err = tx.QueryRow(ctx, `
		WITH claimed AS (
			SELECT event_id, payment_id, candidate_id, amount_inr
			FROM webhook_inbox
			WHERE NOT processed
			ORDER BY received_at_ms
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		),
		-- Deduplicate per candidate within the batch (earliest event wins for confirmation).
		ranked AS (
			SELECT event_id, payment_id, candidate_id, amount_inr,
			       ROW_NUMBER() OVER (PARTITION BY candidate_id ORDER BY event_id) AS rn
			FROM claimed
		),
		upd_apps AS (
			UPDATE applications a
			SET status = 'CONFIRMED',
			    payment_id = r.payment_id,
			    confirmed_at_ms = COALESCE(a.confirmed_at_ms, $2),
			    confirmed_via = COALESCE(a.confirmed_via, 'webhook_inbox'),
			    updated_at_ms = $2
			FROM ranked r
			WHERE r.rn = 1
			  AND a.candidate_id = r.candidate_id
			  AND a.status <> 'CONFIRMED'
			  AND a.allocated_city IS NOT NULL
			RETURNING a.candidate_id, a.payment_id
		),
		ins_pay AS (
			INSERT INTO payment_events (payment_id, event_id, candidate_id, amount_inr, outcome, via, settled_at_ms)
			SELECT r.payment_id, r.event_id, r.candidate_id, r.amount_inr,
			       CASE
			           WHEN EXISTS (
			               SELECT 1 FROM applications a
			               WHERE a.candidate_id = r.candidate_id AND a.payment_id = r.payment_id
			           ) OR EXISTS (
			               SELECT 1 FROM upd_apps u
			               WHERE u.candidate_id = r.candidate_id AND u.payment_id = r.payment_id
			           ) THEN 'CONFIRMED'
			           ELSE 'REFUND_QUEUED'
			       END,
			       'webhook_inbox',
			       $2
			FROM ranked r
			ON CONFLICT (payment_id) DO NOTHING
		),
		mark_done AS (
			UPDATE webhook_inbox w
			SET processed = true, processed_at_ms = $2
			FROM claimed c
			WHERE w.event_id = c.event_id
			RETURNING w.event_id
		)
		SELECT COUNT(*) FROM mark_done`,
		limit, nowMs,
	).Scan(&processed)
	if err != nil {
		return 0, err
	}
	if processed == 0 {
		return 0, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return processed, nil
}

// ReconcileItem represents one settled gateway payment passed to ReconcilePaymentBatch.
type ReconcileItem struct {
	EventID     string
	PaymentID   string
	CandidateID int64
	AmountINR   int
}

// ReconcilePaymentBatch reconciles a batch of settled gateway payments in one
// fast transaction (skipping payments already present in payment_events).
func ReconcilePaymentBatch(ctx context.Context, pool *pgxpool.Pool, items []ReconcileItem, nowMs int64) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	// First check which payment_ids are already recorded so we skip them in O(1).
	existing := make(map[string]struct{}, len(items))
	rows, err := pool.Query(ctx, `SELECT payment_id FROM payment_events`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var pid string
		if rows.Scan(&pid) == nil {
			existing[pid] = struct{}{}
		}
	}
	rows.Close()

	var missing []ReconcileItem
	for _, it := range items {
		if _, ok := existing[it.PaymentID]; !ok {
			missing = append(missing, it)
		}
	}
	if len(missing) == 0 {
		return 0, nil
	}

	// Process missing items in chunks of 500 inside a transaction via pgx.Batch.
	reconciled := 0
	const chunk = 500
	for start := 0; start < len(missing); start += chunk {
		end := start + chunk
		if end > len(missing) {
			end = len(missing)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return reconciled, err
		}
		batch := &pgx.Batch{}
		for _, it := range missing[start:end] {
			batch.Queue(`
				UPDATE applications
				SET status = 'CONFIRMED',
				    payment_id = $2,
				    confirmed_at_ms = COALESCE(confirmed_at_ms, $3),
				    confirmed_via = COALESCE(confirmed_via, 'reconcile'),
				    updated_at_ms = $3
				WHERE candidate_id = $1
				  AND status <> 'CONFIRMED'
				  AND allocated_city IS NOT NULL`,
				it.CandidateID, it.PaymentID, nowMs)
			batch.Queue(`
				INSERT INTO payment_events (payment_id, event_id, candidate_id, amount_inr, outcome, via, settled_at_ms)
				SELECT $1, $2, $3, $4,
				       CASE WHEN EXISTS (
				           SELECT 1 FROM applications WHERE candidate_id = $3 AND payment_id = $1
				       ) THEN 'CONFIRMED' ELSE 'REFUND_QUEUED' END,
				       'reconcile', $5
				ON CONFLICT (payment_id) DO NOTHING`,
				it.PaymentID, it.EventID, it.CandidateID, it.AmountINR, nowMs)
		}
		br := tx.SendBatch(ctx, batch)
		for i := 0; i < batch.Len(); i++ {
			if _, err := br.Exec(); err != nil {
				br.Close()
				_ = tx.Rollback(ctx)
				return reconciled, err
			}
		}
		if err := br.Close(); err != nil {
			_ = tx.Rollback(ctx)
			return reconciled, err
		}
		if err := tx.Commit(ctx); err != nil {
			return reconciled, err
		}
		reconciled += (end - start)
	}
	return reconciled, nil
}

// WriteBehindRecord holds the buffered state of one candidate application in W5.
type WriteBehindRecord struct {
	CandidateID   int64  `json:"candidate_id"`
	Name          string `json:"name"`
	Category      string `json:"category"`
	Choice1       int    `json:"choice1"`
	Choice2       int    `json:"choice2"`
	Choice3       int    `json:"choice3"`
	AllocatedCity int    `json:"allocated_city"`
	DocSHA256     string `json:"doc_sha256"`
	DocBytes      int    `json:"doc_bytes"`
	Status        string `json:"status"`
	PaymentID     string `json:"payment_id"`
	EventID       string `json:"event_id"`
	AmountINR     int    `json:"amount_inr"`
	ConfirmedAtMs int64  `json:"confirmed_at_ms"`
	ConfirmedVia  string `json:"confirmed_via"`
	UpdatedAtMs   int64  `json:"updated_at_ms"`
}

// FlushWriteBehindBatch persists a slice of WriteBehindRecords and city quota
// deltas to PostgreSQL inside a single batched transaction (W5).
func FlushWriteBehindBatch(ctx context.Context, pool *pgxpool.Pool, recs []WriteBehindRecord) error {
	if len(recs) == 0 {
		return nil
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	batch := &pgx.Batch{}
	for _, r := range recs {
		var cityPtr *int
		if r.AllocatedCity > 0 {
			c := r.AllocatedCity
			cityPtr = &c
		}
		var payPtr, viaPtr *string
		var confMsPtr *int64
		if r.PaymentID != "" {
			p := r.PaymentID
			v := r.ConfirmedVia
			if v == "" {
				v = "write_behind"
			}
			cm := r.ConfirmedAtMs
			payPtr = &p
			viaPtr = &v
			confMsPtr = &cm
		}
		var shaPtr *string
		if r.DocSHA256 != "" {
			s := r.DocSHA256
			shaPtr = &s
		}
		batch.Queue(`
			INSERT INTO applications (
				candidate_id, name, category, choice1, choice2, choice3,
				allocated_city, doc_sha256, doc_bytes, status,
				payment_id, confirmed_at_ms, confirmed_via, created_at_ms, updated_at_ms
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$14)
			ON CONFLICT (candidate_id) DO UPDATE SET
				allocated_city  = COALESCE(EXCLUDED.allocated_city, applications.allocated_city),
				doc_sha256      = COALESCE(EXCLUDED.doc_sha256, applications.doc_sha256),
				doc_bytes       = CASE WHEN EXCLUDED.doc_bytes > 0 THEN EXCLUDED.doc_bytes ELSE applications.doc_bytes END,
				status          = CASE
					WHEN applications.status = 'CONFIRMED' THEN 'CONFIRMED'
					WHEN EXCLUDED.status = 'CONFIRMED' THEN 'CONFIRMED'
					ELSE EXCLUDED.status
				END,
				payment_id      = COALESCE(applications.payment_id, EXCLUDED.payment_id),
				confirmed_at_ms = COALESCE(applications.confirmed_at_ms, EXCLUDED.confirmed_at_ms),
				confirmed_via   = COALESCE(applications.confirmed_via, EXCLUDED.confirmed_via),
				updated_at_ms   = EXCLUDED.updated_at_ms`,
			r.CandidateID, r.Name, r.Category, r.Choice1, r.Choice2, r.Choice3,
			cityPtr, shaPtr, r.DocBytes, r.Status,
			payPtr, confMsPtr, viaPtr, r.UpdatedAtMs,
		)
		if r.PaymentID != "" && r.EventID != "" {
			outcome := "CONFIRMED"
			if r.AllocatedCity <= 0 {
				outcome = "REFUND_QUEUED"
			}
			via := r.ConfirmedVia
			if via == "" {
				via = "write_behind"
			}
			batch.Queue(`
				INSERT INTO payment_events (payment_id, event_id, candidate_id, amount_inr, outcome, via, settled_at_ms)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (payment_id) DO NOTHING`,
				r.PaymentID, r.EventID, r.CandidateID, r.AmountINR, outcome, via, r.ConfirmedAtMs,
			)
		}
	}

	// Also sync exam_cities.allocated from the authoritative count in applications.
	batch.Queue(`
		UPDATE exam_cities c
		SET allocated = COALESCE(sub.cnt, 0)
		FROM (
			SELECT allocated_city, COUNT(*)::int AS cnt
			FROM applications
			WHERE allocated_city IS NOT NULL AND status IN ('PENDING_PAYMENT', 'CONFIRMED')
			GROUP BY allocated_city
		) sub
		WHERE c.city_id = sub.allocated_city`)

	br := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			br.Close()
			return err
		}
	}
	if err := br.Close(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
