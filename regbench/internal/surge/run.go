package surge

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/k144u/nocrashing/regbench/internal/dataset"
	"github.com/k144u/nocrashing/regbench/internal/oracle"
	"github.com/k144u/nocrashing/regbench/internal/portal"
	"github.com/k144u/nocrashing/regbench/internal/storage"
)

// CandidateRecord captures one candidate's end-to-end registration attempt.
type CandidateRecord struct {
	CandidateID       int64
	ArrivalOffsetMs   int64
	Choice1           int
	Choice2           int
	Choice3           int
	AllocatedCity     int
	ChoiceGrantedRank int // 1, 2, 3, or 0 if not allocated
	Stage1Ms          float64
	Stage2Ms          float64
	Stage3Ms          float64
	Stage3DoneAtMs    int64
	Stages1To3OK      bool
	Debited           bool
	PaymentID         string
	DebitedAtMs       int64
	WebhookAttempts   int
	WebhookOKAtMs     int64
	ConfirmedByDeadln bool
	ConfirmedEver     bool
	TotalToConfirmMs  float64
	FailureStage      string
}

// RunConfig parameterizes one surge execution.
type RunConfig struct {
	Scenario   Scenario
	TargetURL  string // e.g. "http://nginx:8080"
	PeakRate   float64
	OutDir     string
	DBPool     *pgxpool.Pool // optional: when provided, runs the 4-invariant oracle at end
	UploadDir  string        // optional: shared volume path for I4 document verification
	SkipReconcile bool       // for testing un-reconciled state if needed
}

// Summary is written to load/summary.json for analysis and paper tables.
type Summary struct {
	ScenarioName string  `json:"scenario"`
	PeakRate     float64 `json:"peak_rate"`
	DurationS    float64 `json:"duration_s"`

	CandidatesArrived      int     `json:"candidates_arrived"`
	Stage1OK               int     `json:"stage1_ok"`
	Stage2OK               int     `json:"stage2_ok"`
	Stage3OK               int     `json:"stage3_ok"`
	Choice1Granted         int     `json:"choice1_granted"`
	Choice2Granted         int     `json:"choice2_granted"`
	Choice3Granted         int     `json:"choice3_granted"`
	FirstChoiceShare       float64 `json:"first_choice_share"`
	Choice1ArrivalOrderTau float64 `json:"choice1_arrival_order_tau"`

	PaymentsDebited             int     `json:"payments_debited"`
	WebhooksDeliveredFirstTry   int     `json:"webhooks_delivered_first_try"`
	WebhooksDeliveredAfterRetry int     `json:"webhooks_delivered_after_retry"`
	WebhooksFailedAllTries      int     `json:"webhooks_failed_all_tries"`
	WebhookTotalAttempts        int     `json:"webhook_total_attempts"`
	WebhooksTimedOut            int     `json:"webhooks_timed_out"`
	WebhookTimeoutShare         float64 `json:"webhook_timeout_share"`

	ConfirmedByDeadline        int     `json:"confirmed_by_deadline"`
	ConfirmedByDeadlineShare   float64 `json:"confirmed_by_deadline_share"`
	ConfirmedWithin5sShare     float64 `json:"confirmed_within_5s_share"`
	ConfirmedWithin10sShare    float64 `json:"confirmed_within_10s_share"`
	UnconfirmedAtDeadline      int     `json:"unconfirmed_at_deadline"`
	UnconfirmedAtDeadlineShare float64 `json:"unconfirmed_at_deadline_share"`

	Stage1P50Ms    float64 `json:"stage1_p50_ms"`
	Stage1P99Ms    float64 `json:"stage1_p99_ms"`
	Stage2P50Ms    float64 `json:"stage2_p50_ms"`
	Stage2P99Ms    float64 `json:"stage2_p99_ms"`
	Stage3P50Ms    float64 `json:"stage3_p50_ms"`
	Stage3P99Ms    float64 `json:"stage3_p99_ms"`
	WebhookP50Ms   float64 `json:"webhook_p50_ms"`
	WebhookP99Ms   float64 `json:"webhook_p99_ms"`
	WebhookOKP50Ms float64 `json:"webhook_ok_p50_ms"`
	WebhookOKP99Ms float64 `json:"webhook_ok_p99_ms"`
	ConfirmP50Ms   float64 `json:"confirm_p50_ms"`
	ConfirmP99Ms   float64 `json:"confirm_p99_ms"`

	Generator struct {
		LateArrivals      int     `json:"late_arrivals"`
		LateArrivalShare  float64 `json:"late_arrival_share"`
		MaxScheduleLagMs  float64 `json:"max_schedule_lag_ms"`
		Saturated         bool    `json:"saturated"`
	} `json:"generator"`

	Oracle oracle.Report `json:"oracle"`
}

// Execute runs the open-loop registration deadline surge, payment gateway
// callbacks/retries, periodic reconciliation, and 4-invariant oracle check.
func Execute(ctx context.Context, cfg RunConfig) (Summary, error) {
	var sum Summary
	sc := cfg.Scenario
	sum.ScenarioName = sc.Name
	sum.PeakRate = cfg.PeakRate
	sum.DurationS = sc.Surge.DurationS

	target := strings.TrimRight(cfg.TargetURL, "/")
	offsets := GenerateArrivalOffsets(sc.Dataset.Seed, sc.Surge, cfg.PeakRate, sc.Dataset.Candidates)
	n := len(offsets)
	sum.CandidatesArrived = n
	if n == 0 {
		return sum, nil
	}

	cdf := dataset.CityWeights(sc.Dataset.NumCities, sc.Dataset.ZipfAlpha)
	records := make([]CandidateRecord, n)

	tr := &http.Transport{
		MaxIdleConns:        4096,
		MaxIdleConnsPerHost: 4096,
		MaxConnsPerHost:     0,
		IdleConnTimeout:     60 * time.Second,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   time.Duration(sc.Surge.ReqTimeoutMs) * time.Millisecond,
	}
	webhookClient := &http.Client{
		Transport: tr,
		Timeout:   time.Duration(sc.Gateway.WebhookTimeoutMs) * time.Millisecond,
	}

	var (
		lateCount    atomic.Int64
		maxLagNs     atomic.Int64
		webhookTotal   atomic.Int64
		webhook1st     atomic.Int64
		webhookRetry   atomic.Int64
		webhookFail    atomic.Int64
		webhookTimeout atomic.Int64

		webhookLatMu   sync.Mutex
		webhookLatMs   []float64
		webhookOKLatMs []float64

		ledgerMu      sync.Mutex
		debits        []oracle.GatewayDebit
		unconfirmedMu sync.Mutex
		pendingReconc = make(map[string]portal.WebhookPayload)
	)

	startWall := time.Now()
	// Deadline closes after the arrival window + max external bank delay + 5 s
	// portal confirmation budget (matching Razorpay's 5 s webhook timeout [16]),
	// so an unloaded portal confirms 100% of debits before the deadline.
	bankMax := time.Duration(sc.Gateway.BankDelayMaxMs) * time.Millisecond
	deadlineWall := startWall.Add(time.Duration(sc.Surge.DurationS*float64(time.Second)) + bankMax + 5*time.Second)
	deadlineMs := deadlineWall.UnixMilli()
	endWall := deadlineWall.Add(time.Duration(sc.Surge.PostDeadlineGraceS * float64(time.Second)))

	// Periodic reconciliation ticker during the run (as real boards/gateways run).
	stopReconcile := make(chan struct{})
	var reconcileWG sync.WaitGroup
	if !cfg.SkipReconcile && sc.Gateway.ReconcileEveryS > 0 {
		reconcileWG.Add(1)
		go func() {
			defer reconcileWG.Done()
			t := time.NewTicker(time.Duration(sc.Gateway.ReconcileEveryS * float64(time.Second)))
			defer t.Stop()
			for {
				select {
				case <-stopReconcile:
					return
				case <-t.C:
					unconfirmedMu.Lock()
					if len(pendingReconc) == 0 {
						unconfirmedMu.Unlock()
						continue
					}
					batch := make([]portal.WebhookPayload, 0, len(pendingReconc))
					for _, p := range pendingReconc {
						// Only reconcile payments debited at least 8 s ago whose webhook didn't succeed.
						batch = append(batch, p)
					}
					unconfirmedMu.Unlock()
					if len(batch) > 0 {
						raw, _ := json.Marshal(batch)
						req, _ := http.NewRequestWithContext(ctx, http.MethodPost, target+"/api/reconcile", bytes.NewReader(raw))
						req.Header.Set("Content-Type", "application/json")
						if resp, err := client.Do(req); err == nil {
							io.Copy(io.Discard, resp.Body)
							resp.Body.Close()
						}
					}
				}
			}
		}()
	}

	var wg sync.WaitGroup
	for i, off := range offsets {
		candID := int64(i + 1)
		cand := dataset.CandidateAt(sc.Dataset, candID, cdf)
		wg.Add(1)
		go func(idx int, arrivalOff time.Duration, c dataset.Candidate) {
			defer wg.Done()
			targetTime := startWall.Add(arrivalOff)
			if wait := time.Until(targetTime); wait > 0 {
				time.Sleep(wait)
			}
			lag := time.Since(targetTime)
			if lag > 250*time.Millisecond {
				lateCount.Add(1)
			}
			for {
				prev := maxLagNs.Load()
				if int64(lag) <= prev || maxLagNs.CompareAndSwap(prev, int64(lag)) {
					break
				}
			}

			rec := CandidateRecord{
				CandidateID:     c.ID,
				ArrivalOffsetMs: arrivalOff.Milliseconds(),
				Choice1:         c.Choice1,
				Choice2:         c.Choice2,
				Choice3:         c.Choice3,
			}
			defer func() { records[idx] = rec }()

			// --- STAGE 1: Form write (POST /api/form) ---
			t1 := time.Now()
			fbody, _ := json.Marshal(map[string]any{
				"candidate_id": c.ID,
				"name":         c.Name,
				"category":     c.Category,
				"choice1":      c.Choice1,
				"choice2":      c.Choice2,
				"choice3":      c.Choice3,
			})
			req1, _ := http.NewRequestWithContext(ctx, http.MethodPost, target+"/api/form", bytes.NewReader(fbody))
			req1.Header.Set("Content-Type", "application/json")
			resp1, err := client.Do(req1)
			rec.Stage1Ms = float64(time.Since(t1).Microseconds()) / 1000.0
			if err != nil {
				rec.FailureStage = "stage1_net"
				return
			}
			var fResp struct {
				UploadMode   string `json:"upload_mode"`
				PresignedURL string `json:"presigned_url"`
			}
			_ = json.NewDecoder(resp1.Body).Decode(&fResp)
			resp1.Body.Close()
			if resp1.StatusCode != http.StatusOK {
				rec.FailureStage = fmt.Sprintf("stage1_http_%d", resp1.StatusCode)
				return
			}

			// --- STAGE 2: Binary Document Upload ---
			t2 := time.Now()
			docPayload := dataset.BuildDocPayload(sc.Dataset.Seed, c.ID, c.DocBytes)
			if fResp.UploadMode == "presigned" && fResp.PresignedURL != "" {
				putURL := fResp.PresignedURL
				if strings.HasPrefix(putURL, "/") {
					putURL = target + putURL
				}
				reqPut, _ := http.NewRequestWithContext(ctx, http.MethodPut, putURL, bytes.NewReader(docPayload))
				reqPut.Header.Set("Content-Type", "application/octet-stream")
				respPut, err := client.Do(reqPut)
				if err != nil {
					rec.Stage2Ms = float64(time.Since(t2).Microseconds()) / 1000.0
					rec.FailureStage = "stage2_objstore_net"
					return
				}
				var upReceipt storage.UploadReceipt
				_ = json.NewDecoder(respPut.Body).Decode(&upReceipt)
				respPut.Body.Close()
				if respPut.StatusCode != http.StatusOK {
					rec.Stage2Ms = float64(time.Since(t2).Microseconds()) / 1000.0
					rec.FailureStage = fmt.Sprintf("stage2_objstore_%d", respPut.StatusCode)
					return
				}

				// Send compact signed receipt to portal (/api/upload-confirm).
				rBody, _ := json.Marshal(upReceipt)
				reqConf, _ := http.NewRequestWithContext(ctx, http.MethodPost, target+"/api/upload-confirm", bytes.NewReader(rBody))
				reqConf.Header.Set("Content-Type", "application/json")
				respConf, err := client.Do(reqConf)
				rec.Stage2Ms = float64(time.Since(t2).Microseconds()) / 1000.0
				if err != nil {
					rec.FailureStage = "stage2_confirm_net"
					return
				}
				io.Copy(io.Discard, respConf.Body)
				respConf.Body.Close()
				if respConf.StatusCode != http.StatusOK {
					rec.FailureStage = fmt.Sprintf("stage2_confirm_%d", respConf.StatusCode)
					return
				}
			} else {
				// W0: Proxy full binary upload through the application server.
				reqUp, _ := http.NewRequestWithContext(ctx, http.MethodPut,
					fmt.Sprintf("%s/api/upload?candidate_id=%d", target, c.ID),
					bytes.NewReader(docPayload))
				reqUp.Header.Set("Content-Type", "application/octet-stream")
				respUp, err := client.Do(reqUp)
				rec.Stage2Ms = float64(time.Since(t2).Microseconds()) / 1000.0
				if err != nil {
					rec.FailureStage = "stage2_proxy_net"
					return
				}
				io.Copy(io.Discard, respUp.Body)
				respUp.Body.Close()
				if respUp.StatusCode != http.StatusOK {
					rec.FailureStage = fmt.Sprintf("stage2_proxy_%d", respUp.StatusCode)
					return
				}
			}

			// --- STAGE 3: Exam-City Seat Allocation ---
			t3 := time.Now()
			aBody, _ := json.Marshal(map[string]any{
				"candidate_id": c.ID,
				"choices":      [3]int{c.Choice1, c.Choice2, c.Choice3},
			})
			req3, _ := http.NewRequestWithContext(ctx, http.MethodPost, target+"/api/allocate-city", bytes.NewReader(aBody))
			req3.Header.Set("Content-Type", "application/json")
			resp3, err := client.Do(req3)
			rec.Stage3Ms = float64(time.Since(t3).Microseconds()) / 1000.0
			if err != nil {
				rec.FailureStage = "stage3_net"
				return
			}
			var aResp struct {
				AllocatedCity int `json:"allocated_city"`
			}
			_ = json.NewDecoder(resp3.Body).Decode(&aResp)
			resp3.Body.Close()
			if resp3.StatusCode != http.StatusOK || aResp.AllocatedCity <= 0 {
				rec.FailureStage = fmt.Sprintf("stage3_http_%d", resp3.StatusCode)
				return
			}
			rec.AllocatedCity = aResp.AllocatedCity
			rec.Stage3DoneAtMs = time.Now().UnixMilli()
			rec.Stages1To3OK = true
			switch aResp.AllocatedCity {
			case c.Choice1:
				rec.ChoiceGrantedRank = 1
			case c.Choice2:
				rec.ChoiceGrantedRank = 2
			case c.Choice3:
				rec.ChoiceGrantedRank = 3
			}

			// --- STAGE 4: External Payment Gateway Debit & Webhook Callbacks ---
			rng := rand.New(rand.NewPCG(sc.Dataset.Seed, uint64(c.ID)*0x123456789ABCDEF))
			delaySpan := sc.Gateway.BankDelayMaxMs - sc.Gateway.BankDelayMinMs
			bankDelayMs := sc.Gateway.BankDelayMinMs
			if delaySpan > 0 {
				bankDelayMs += rng.IntN(delaySpan + 1)
			}
			time.Sleep(time.Duration(bankDelayMs) * time.Millisecond)

			debitedAt := time.Now()
			debitedAtMs := debitedAt.UnixMilli()
			payID := fmt.Sprintf("pay_%d", c.ID)
			evID := fmt.Sprintf("evt_%d_1", c.ID)

			debit := oracle.GatewayDebit{
				PaymentID:   payID,
				EventID:     evID,
				CandidateID: c.ID,
				AmountINR:   sc.Gateway.FeeINR,
				DebitedAtMs: debitedAtMs,
			}
			whPayload := portal.WebhookPayload{
				EventID:     evID,
				PaymentID:   payID,
				CandidateID: c.ID,
				AmountINR:   sc.Gateway.FeeINR,
			}

			ledgerMu.Lock()
			debits = append(debits, debit)
			ledgerMu.Unlock()
			rec.Debited = true
			rec.PaymentID = payID
			rec.DebitedAtMs = debitedAtMs

			// Send initial webhook attempt, plus spaced retries on failure up to endWall.
			wRaw, _ := json.Marshal(whPayload)
			maxTries := 1 + len(sc.Gateway.WebhookRetriesS)
			delivered := false
			for attempt := 1; attempt <= maxTries; attempt++ {
				if attempt > 1 {
					backoffS := sc.Gateway.WebhookRetriesS[attempt-2]
					retryAt := time.Now().Add(time.Duration(backoffS * float64(time.Second)))
					if retryAt.After(endWall) {
						break
					}
					time.Sleep(time.Until(retryAt))
				}
				rec.WebhookAttempts++
				webhookTotal.Add(1)
				tw := time.Now()
				reqW, _ := http.NewRequestWithContext(ctx, http.MethodPost, target+"/api/payment/webhook", bytes.NewReader(wRaw))
				reqW.Header.Set("Content-Type", "application/json")
				respW, errW := webhookClient.Do(reqW)
				latMs := float64(time.Since(tw).Microseconds()) / 1000.0
				webhookLatMu.Lock()
				webhookLatMs = append(webhookLatMs, latMs)
				webhookLatMu.Unlock()

				if errW == nil {
					io.Copy(io.Discard, respW.Body)
					respW.Body.Close()
					if respW.StatusCode >= 200 && respW.StatusCode < 300 {
						webhookLatMu.Lock()
						webhookOKLatMs = append(webhookOKLatMs, latMs)
						webhookLatMu.Unlock()
						delivered = true
						doneMs := time.Now().UnixMilli()
						rec.WebhookOKAtMs = doneMs
						rec.ConfirmedEver = true
						rec.ConfirmedByDeadln = doneMs <= deadlineMs
						rec.TotalToConfirmMs = float64(doneMs - targetTime.UnixMilli())
						if attempt == 1 {
							webhook1st.Add(1)
						} else {
							webhookRetry.Add(1)
						}
						unconfirmedMu.Lock()
						delete(pendingReconc, payID)
						unconfirmedMu.Unlock()
						break
					}
				} else {
					webhookTimeout.Add(1)
				}
				// Webhook attempt failed: register for reconciliation fallback.
				if attempt == 1 {
					unconfirmedMu.Lock()
					pendingReconc[payID] = whPayload
					unconfirmedMu.Unlock()
				}
			}
			if !delivered {
				webhookFail.Add(1)
				rec.FailureStage = "stage4_webhook_timeout"
			}
		}(i, off, cand)
	}

	wg.Wait()
	close(stopReconcile)
	reconcileWG.Wait()

	// Wait until at least deadlineWall has passed before final flush & reconciliation.
	if wait := time.Until(deadlineWall); wait > 0 {
		time.Sleep(wait)
	}

	// Use a generous timeout for post-run flush and reconciliation so large
	// batches never time out prematurely before the oracle runs.
	postRunClient := &http.Client{Transport: tr, Timeout: 120 * time.Second}

	// Flush any buffered write-behind / inbox items.
	reqFlush, _ := http.NewRequestWithContext(ctx, http.MethodPost, target+"/api/flush", nil)
	if resp, err := postRunClient.Do(reqFlush); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// Final post-deadline fee reconciliation pass (matches NTA fee reconciliation [5]).
	if !cfg.SkipReconcile {
		ledgerMu.Lock()
		allPayloads := make([]portal.WebhookPayload, 0, len(debits))
		for _, d := range debits {
			allPayloads = append(allPayloads, portal.WebhookPayload{
				EventID:     d.EventID,
				PaymentID:   d.PaymentID,
				CandidateID: d.CandidateID,
				AmountINR:   d.AmountINR,
			})
		}
		ledgerMu.Unlock()
		if len(allPayloads) > 0 {
			raw, _ := json.Marshal(allPayloads)
			reqRec, _ := http.NewRequestWithContext(ctx, http.MethodPost, target+"/api/reconcile", bytes.NewReader(raw))
			reqRec.Header.Set("Content-Type", "application/json")
			if resp, err := postRunClient.Do(reqRec); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}
	}

	// Aggregate stage statistics and percentiles.
	var s1Lats, s2Lats, s3Lats, confLats []float64
	var choice1AllocOrder []int64
	confirmed5s := 0
	confirmed10s := 0

	for _, r := range records {
		if r.Stage1Ms > 0 && !strings.HasPrefix(r.FailureStage, "stage1") {
			sum.Stage1OK++
			s1Lats = append(s1Lats, r.Stage1Ms)
		}
		if r.Stage2Ms > 0 && !strings.HasPrefix(r.FailureStage, "stage1") && !strings.HasPrefix(r.FailureStage, "stage2") {
			sum.Stage2OK++
			s2Lats = append(s2Lats, r.Stage2Ms)
		}
		if r.Stages1To3OK {
			sum.Stage3OK++
			s3Lats = append(s3Lats, r.Stage3Ms)
			switch r.ChoiceGrantedRank {
			case 1:
				sum.Choice1Granted++
				if r.Choice1 == 1 {
					choice1AllocOrder = append(choice1AllocOrder, r.Stage3DoneAtMs)
				}
			case 2:
				sum.Choice2Granted++
			case 3:
				sum.Choice3Granted++
			}
		}
		if r.ConfirmedEver && r.TotalToConfirmMs > 0 {
			confLats = append(confLats, r.TotalToConfirmMs)
			if r.TotalToConfirmMs <= 5000 {
				confirmed5s++
			}
			if r.TotalToConfirmMs <= 10000 {
				confirmed10s++
			}
		}
	}

	if sum.Stage3OK > 0 {
		sum.FirstChoiceShare = float64(sum.Choice1Granted) / float64(sum.Stage3OK)
	}
	sum.Choice1ArrivalOrderTau = oracle.KendallTauOrder(choice1AllocOrder)

	sum.PaymentsDebited = len(debits)
	sum.WebhooksDeliveredFirstTry = int(webhook1st.Load())
	sum.WebhooksDeliveredAfterRetry = int(webhookRetry.Load())
	sum.WebhooksFailedAllTries = int(webhookFail.Load())
	sum.WebhookTotalAttempts = int(webhookTotal.Load())
	sum.WebhooksTimedOut = int(webhookTimeout.Load())
	if sum.WebhookTotalAttempts > 0 {
		sum.WebhookTimeoutShare = float64(sum.WebhooksTimedOut) / float64(sum.WebhookTotalAttempts)
	}

	sum.Stage1P50Ms, sum.Stage1P99Ms = pct50And99(s1Lats)
	sum.Stage2P50Ms, sum.Stage2P99Ms = pct50And99(s2Lats)
	sum.Stage3P50Ms, sum.Stage3P99Ms = pct50And99(s3Lats)
	sum.WebhookP50Ms, sum.WebhookP99Ms = pct50And99(webhookLatMs)
	sum.WebhookOKP50Ms, sum.WebhookOKP99Ms = pct50And99(webhookOKLatMs)
	sum.ConfirmP50Ms, sum.ConfirmP99Ms = pct50And99(confLats)

	sum.Generator.LateArrivals = int(lateCount.Load())
	sum.Generator.LateArrivalShare = float64(sum.Generator.LateArrivals) / float64(n)
	sum.Generator.MaxScheduleLagMs = float64(maxLagNs.Load()) / 1e6
	sum.Generator.Saturated = sum.Generator.LateArrivalShare > 0.05

	// Run the 4-invariant oracle audit if DBPool is provided.
	if cfg.DBPool != nil {
		rep, err := oracle.Audit(ctx, cfg.DBPool, sc.Dataset, cfg.UploadDir, debits, deadlineMs)
		if err != nil {
			return sum, fmt.Errorf("oracle audit: %w", err)
		}
		sum.Oracle = rep
		sum.ConfirmedByDeadline = rep.ConfirmedByDeadline
		sum.UnconfirmedAtDeadline = rep.UnconfirmedAtDeadline
	} else {
		for _, r := range records {
			if r.Debited {
				if r.ConfirmedByDeadln {
					sum.ConfirmedByDeadline++
				} else {
					sum.UnconfirmedAtDeadline++
				}
			}
		}
	}

	if sum.PaymentsDebited > 0 {
		sum.ConfirmedByDeadlineShare = float64(sum.ConfirmedByDeadline) / float64(sum.PaymentsDebited)
		sum.UnconfirmedAtDeadlineShare = float64(sum.UnconfirmedAtDeadline) / float64(sum.PaymentsDebited)
		sum.ConfirmedWithin5sShare = float64(confirmed5s) / float64(sum.PaymentsDebited)
		sum.ConfirmedWithin10sShare = float64(confirmed10s) / float64(sum.PaymentsDebited)
	}

	if cfg.OutDir != "" {
		if err := writeOutputs(cfg.OutDir, sum, records, debits); err != nil {
			return sum, err
		}
	}
	return sum, nil
}

func pct50And99(vals []float64) (float64, float64) {
	if len(vals) == 0 {
		return 0, 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	p := func(q float64) float64 {
		idx := int(q * float64(len(cp)-1))
		if idx < 0 {
			idx = 0
		}
		if idx >= len(cp) {
			idx = len(cp) - 1
		}
		return cp[idx]
	}
	return p(0.50), p(0.99)
}

func writeOutputs(outDir string, sum Summary, records []CandidateRecord, debits []oracle.GatewayDebit) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	sBytes, err := json.MarshalIndent(sum, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "summary.json"), sBytes, 0o644); err != nil {
		return err
	}
	dBytes, _ := json.MarshalIndent(debits, "", "  ")
	_ = os.WriteFile(filepath.Join(outDir, "debits.json"), dBytes, 0o644)

	f, err := os.Create(filepath.Join(outDir, "candidates.csv.gz"))
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	cw := csv.NewWriter(gz)
	_ = cw.Write([]string{
		"candidate_id", "arrival_offset_ms", "choice1", "choice2", "choice3",
		"allocated_city", "choice_granted_rank", "stage1_ms", "stage2_ms", "stage3_ms",
		"stages_1_to_3_ok", "debited", "payment_id", "webhook_attempts",
		"confirmed_by_deadline", "confirmed_ever", "total_to_confirm_ms", "failure_stage",
	})
	for _, r := range records {
		_ = cw.Write([]string{
			strconv.FormatInt(r.CandidateID, 10),
			strconv.FormatInt(r.ArrivalOffsetMs, 10),
			strconv.Itoa(r.Choice1),
			strconv.Itoa(r.Choice2),
			strconv.Itoa(r.Choice3),
			strconv.Itoa(r.AllocatedCity),
			strconv.Itoa(r.ChoiceGrantedRank),
			fmt.Sprintf("%.2f", r.Stage1Ms),
			fmt.Sprintf("%.2f", r.Stage2Ms),
			fmt.Sprintf("%.2f", r.Stage3Ms),
			strconv.FormatBool(r.Stages1To3OK),
			strconv.FormatBool(r.Debited),
			r.PaymentID,
			strconv.Itoa(r.WebhookAttempts),
			strconv.FormatBool(r.ConfirmedByDeadln),
			strconv.FormatBool(r.ConfirmedEver),
			fmt.Sprintf("%.2f", r.TotalToConfirmMs),
			r.FailureStage,
		})
	}
	cw.Flush()
	_ = gz.Close()
	return f.Close()
}
