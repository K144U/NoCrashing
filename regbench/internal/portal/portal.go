// Package portal implements the six examination registration portal designs
// (W0 through W5), each adding exactly one decoupling step over the previous design:
//
//   - W0: Monolith baseline (uploads through app; row-lock seat allocation;
//         synchronous payment webhook processing; periodic gateway reconciliation).
//   - W1: + Presigned direct uploads to object storage (app only verifies HMAC receipt).
//   - W2: + Idempotent webhook inbox (callbacks stored keyed by event_id and processed asynchronously).
//   - W3: + Single conditional SQL seat allocation across candidate choices (no FOR UPDATE read lock).
//   - W4: + Atomic Redis Lua seat reservation (confirmed applications still written to PostgreSQL per request).
//   - W5: + Batched write-behind from Redis to PostgreSQL every WriteBehindInterval (default 50 ms).
package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/k144u/nocrashing/regbench/internal/dataset"
	"github.com/k144u/nocrashing/regbench/internal/db"
	"github.com/k144u/nocrashing/regbench/internal/metrics"
	"github.com/k144u/nocrashing/regbench/internal/storage"
)

// Design identifiers.
const (
	DesignW0 = "w0"
	DesignW1 = "w1"
	DesignW2 = "w2"
	DesignW3 = "w3"
	DesignW4 = "w4"
	DesignW5 = "w5"
)

// Quota allocation modes derived from Design.
const (
	QuotaRowLock  = "rowlock"   // W0, W1, W2
	QuotaCondSQL  = "condsql"   // W3
	QuotaRedisLua = "redis_lua" // W4, W5
)

// Config controls one registration portal instance.
type Config struct {
	Design string

	DB    *pgxpool.Pool
	Redis *redis.Client

	UploadDir      string // local upload dir for W0
	ObjStorePublic string // base URL for presigned PUT in W1-W5 (e.g. "http://nginx:8080/objstore")
	PresignSecret  string

	MaxWorkers  int
	MaxQueue    int
	WorkTimeout time.Duration
	FormCost    WorkCost

	WriteBehindInterval time.Duration // W5 batch flush interval (default 50 ms)
	InboxPollInterval   time.Duration // W2-W4 async inbox drain interval (default 25 ms)
}

// Features summarizes which decoupling steps are active for a design.
type Features struct {
	DirectUpload bool
	WebhookInbox bool
	QuotaMode    string
	WriteBehind  bool
}

// FeaturesFor returns the exact cumulative feature set for design w0..w5.
func FeaturesFor(design string) (Features, error) {
	switch design {
	case DesignW0:
		return Features{DirectUpload: false, WebhookInbox: false, QuotaMode: QuotaRowLock, WriteBehind: false}, nil
	case DesignW1:
		return Features{DirectUpload: true, WebhookInbox: false, QuotaMode: QuotaRowLock, WriteBehind: false}, nil
	case DesignW2:
		return Features{DirectUpload: true, WebhookInbox: true, QuotaMode: QuotaRowLock, WriteBehind: false}, nil
	case DesignW3:
		return Features{DirectUpload: true, WebhookInbox: true, QuotaMode: QuotaCondSQL, WriteBehind: false}, nil
	case DesignW4:
		return Features{DirectUpload: true, WebhookInbox: true, QuotaMode: QuotaRedisLua, WriteBehind: false}, nil
	case DesignW5:
		return Features{DirectUpload: true, WebhookInbox: true, QuotaMode: QuotaRedisLua, WriteBehind: true}, nil
	default:
		return Features{}, fmt.Errorf("unknown design %q", design)
	}
}

// Redis Lua script for atomic exam-city seat reservation across 3 ranked choices.
// KEYS[1] = cand:<id>:city
// KEYS[2..4] = city:<c1>:rem, city:<c2>:rem, city:<c3>:rem
// ARGV[1..3] = c1, c2, c3
var luaAllocateCity = redis.NewScript(`
local existing = redis.call("GET", KEYS[1])
if existing and tonumber(existing) and tonumber(existing) > 0 then
    return tonumber(existing)
end
for i = 1, 3 do
    local rem = tonumber(redis.call("GET", KEYS[i+1]) or "0")
    if rem > 0 then
        redis.call("DECR", KEYS[i+1])
        redis.call("SET", KEYS[1], ARGV[i])
        return tonumber(ARGV[i])
    end
end
return 0
`)

type wbShard struct {
	mu    sync.Mutex
	dirty map[int64]db.WriteBehindRecord
}

// Server is the HTTP handler and background worker coordinator for one design.
type Server struct {
	cfg      Config
	feat     Features
	m        *metrics.Registry
	workers  chan struct{}
	queued   *metrics.Gauge
	inflight *metrics.Gauge

	histForm    *metrics.Histogram
	histUpload  *metrics.Histogram
	histQuota   *metrics.Histogram
	histWebhook *metrics.Histogram
	histBatch   *metrics.Histogram

	wbShards [256]wbShard

	stopCh chan struct{}
	wg     sync.WaitGroup
}

// New constructs and starts a registration portal server.
func New(cfg Config) (*Server, error) {
	feat, err := FeaturesFor(cfg.Design)
	if err != nil {
		return nil, err
	}
	if cfg.WorkTimeout == 0 {
		cfg.WorkTimeout = 15 * time.Second
	}
	if cfg.WriteBehindInterval == 0 {
		cfg.WriteBehindInterval = 50 * time.Millisecond
	}
	if cfg.InboxPollInterval == 0 {
		cfg.InboxPollInterval = 25 * time.Millisecond
	}
	if cfg.PresignSecret == "" {
		cfg.PresignSecret = "regbench-secret-2026"
	}
	m := metrics.New("portal")
	s := &Server{
		cfg:         cfg,
		feat:        feat,
		m:           m,
		queued:      m.Gauge("queued"),
		inflight:    m.Gauge("inflight"),
		histForm:    m.Histogram("stage1_form"),
		histUpload:  m.Histogram("stage2_upload"),
		histQuota:   m.Histogram("stage3_quota"),
		histWebhook: m.Histogram("stage4_webhook"),
		histBatch:   m.Histogram("write_behind_flush"),
		stopCh:      make(chan struct{}),
	}
	for i := range s.wbShards {
		s.wbShards[i].dirty = make(map[int64]db.WriteBehindRecord)
	}
	if cfg.MaxWorkers > 0 {
		s.workers = make(chan struct{}, cfg.MaxWorkers)
	}
	if cfg.DB != nil {
		m.GaugeFunc("db_pool_acquired", func() int64 { return int64(cfg.DB.Stat().AcquiredConns()) })
		m.GaugeFunc("db_pool_empty_acquires_total", func() int64 { return cfg.DB.Stat().EmptyAcquireCount() })
	}
	return s, nil
}

// StartBackground launches the asynchronous webhook-inbox processor (W2-W4)
// and/or the write-behind batch flusher (W5).
func (s *Server) StartBackground() {
	if s.feat.WebhookInbox && !s.feat.WriteBehind && s.cfg.DB != nil {
		s.wg.Add(1)
		go s.runInboxWorker()
	}
	if s.feat.WriteBehind && s.cfg.DB != nil {
		s.wg.Add(1)
		go s.runWriteBehindFlusher()
	}
}

// Close stops background loops and performs a final flush.
func (s *Server) Close() {
	close(s.stopCh)
	s.wg.Wait()
}

// InitRedisQuotas loads the exam_cities capacities from PostgreSQL into Redis
// for designs W4 and W5.
func (s *Server) InitRedisQuotas(ctx context.Context) error {
	if s.cfg.Redis == nil || s.cfg.DB == nil {
		return nil
	}
	rows, err := s.cfg.DB.Query(ctx, `SELECT city_id, capacity - allocated FROM exam_cities`)
	if err != nil {
		return err
	}
	defer rows.Close()
	pipe := s.cfg.Redis.Pipeline()
	for rows.Next() {
		var cityID, rem int
		if err := rows.Scan(&cityID, &rem); err != nil {
			return err
		}
		pipe.Set(ctx, fmt.Sprintf("city:%d:rem", cityID), rem, 0)
	}
	_, err = pipe.Exec(ctx)
	return err
}

// Routes returns the HTTP mux for the registration portal.
func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/form", s.handleForm)
	mux.HandleFunc("/api/upload", s.handleProxyUpload)
	mux.HandleFunc("/api/upload-confirm", s.handleUploadConfirm)
	mux.HandleFunc("/api/allocate-city", s.handleAllocateCity)
	mux.HandleFunc("/api/payment/webhook", s.handleWebhook)
	mux.HandleFunc("/api/reconcile", s.handleReconcileBatch)
	mux.HandleFunc("/api/flush", s.handleFlushNow)
	mux.HandleFunc("/api/receipt", s.handleReceipt)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/metrics", s.m.ServeMetrics)
	mux.HandleFunc("/stats", s.m.ServeStats)
	return mux
}

func (s *Server) acquireWorker(w http.ResponseWriter, r *http.Request) bool {
	if s.workers == nil {
		return true
	}
	s.queued.Add(1)
	if s.cfg.MaxQueue > 0 && s.queued.Value() > int64(s.cfg.MaxQueue) {
		s.queued.Add(-1)
		s.m.Counter("responses_503_queue_full").Inc()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "queue full"})
		return false
	}
	select {
	case s.workers <- struct{}{}:
		s.queued.Add(-1)
		return true
	case <-r.Context().Done():
		s.queued.Add(-1)
		s.m.Counter("dropped_in_queue").Inc()
		return false
	}
}

func (s *Server) releaseWorker() {
	if s.workers != nil {
		<-s.workers
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if s.cfg.DB != nil {
		if err := s.cfg.DB.Ping(ctx); err != nil {
			http.Error(w, "db: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	if s.cfg.Redis != nil && (s.feat.QuotaMode == QuotaRedisLua || s.feat.WriteBehind) {
		if err := s.cfg.Redis.Ping(ctx).Err(); err != nil {
			http.Error(w, "redis: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	w.Write([]byte("ok\n"))
}

// Stage 1: POST /api/form
type formRequest struct {
	CandidateID int64  `json:"candidate_id"`
	Name        string `json:"name"`
	Category    string `json:"category"`
	Choice1     int    `json:"choice1"`
	Choice2     int    `json:"choice2"`
	Choice3     int    `json:"choice3"`
}

type formResponse struct {
	CandidateID  int64  `json:"candidate_id"`
	UploadMode   string `json:"upload_mode"` // "proxy" (W0) or "presigned" (W1-W5)
	PresignedURL string `json:"presigned_url,omitempty"`
}

func (s *Server) handleForm(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.inflight.Add(1)
	defer func() {
		s.inflight.Add(-1)
		s.histForm.Observe(time.Since(start))
	}()
	s.m.Counter("stage1_requests").Inc()

	if !s.acquireWorker(w, r) {
		return
	}
	defer s.releaseWorker()

	var req formRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CandidateID <= 0 {
		s.m.Counter("stage1_400").Inc()
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid form payload"})
		return
	}
	s.cfg.FormCost.Spend()
	nowMs := time.Now().UnixMilli()

	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.WorkTimeout)
	defer cancel()

	if s.feat.WriteBehind {
		if err := s.updateWriteBehind(ctx, req.CandidateID, func(rec *db.WriteBehindRecord) {
			rec.CandidateID = req.CandidateID
			rec.Name = req.Name
			rec.Category = req.Category
			rec.Choice1 = req.Choice1
			rec.Choice2 = req.Choice2
			rec.Choice3 = req.Choice3
			if rec.Status == "" {
				rec.Status = db.StatusDraft
			}
			rec.UpdatedAtMs = nowMs
		}); err != nil {
			s.m.Counter("stage1_500").Inc()
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
	} else {
		_, err := db.UpsertForm(ctx, s.cfg.DB, dataset.Candidate{
			ID:       req.CandidateID,
			Name:     req.Name,
			Category: req.Category,
			Choice1:  req.Choice1,
			Choice2:  req.Choice2,
			Choice3:  req.Choice3,
		}, nowMs)
		if err != nil {
			s.m.Counter("stage1_500").Inc()
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
	}

	resp := formResponse{CandidateID: req.CandidateID, UploadMode: "proxy"}
	if s.feat.DirectUpload {
		expMs := nowMs + 10*60*1000
		sig := storage.SignPresignedPUT(s.cfg.PresignSecret, req.CandidateID, expMs)
		resp.UploadMode = "presigned"
		resp.PresignedURL = fmt.Sprintf("%s/upload?candidate_id=%d&exp=%d&sig=%s",
			s.cfg.ObjStorePublic, req.CandidateID, expMs, sig)
	}
	s.m.Counter("stage1_ok").Inc()
	writeJSON(w, http.StatusOK, resp)
}

// Stage 2a (W0 only): PUT /api/upload?candidate_id=X — proxies binary upload through the application server.
func (s *Server) handleProxyUpload(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.inflight.Add(1)
	defer func() {
		s.inflight.Add(-1)
		s.histUpload.Observe(time.Since(start))
	}()
	s.m.Counter("stage2_proxy_requests").Inc()

	if !s.acquireWorker(w, r) {
		return
	}
	defer s.releaseWorker()

	cid, err := strconv.ParseInt(r.URL.Query().Get("candidate_id"), 10, 64)
	if err != nil || cid <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid candidate_id"})
		return
	}

	shaHex, size, err := storage.WriteDocument(s.cfg.UploadDir, cid, r.Body, 2*1024*1024)
	if err != nil {
		s.m.Counter("stage2_500").Inc()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "upload write failed"})
		return
	}
	s.m.Counter("upload_bytes_proxied").Add(int64(size))

	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.WorkTimeout)
	defer cancel()
	if err := db.RecordUpload(ctx, s.cfg.DB, cid, shaHex, size, time.Now().UnixMilli()); err != nil {
		s.m.Counter("stage2_500").Inc()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	s.m.Counter("stage2_ok").Inc()
	writeJSON(w, http.StatusOK, map[string]any{"candidate_id": cid, "sha256": shaHex, "size": size})
}

// Stage 2b (W1-W5): POST /api/upload-confirm — verifies the 64-byte HMAC receipt from objstore.
func (s *Server) handleUploadConfirm(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.inflight.Add(1)
	defer func() {
		s.inflight.Add(-1)
		s.histUpload.Observe(time.Since(start))
	}()
	s.m.Counter("stage2_confirm_requests").Inc()

	if !s.acquireWorker(w, r) {
		return
	}
	defer s.releaseWorker()

	var rec storage.UploadReceipt
	if err := json.NewDecoder(r.Body).Decode(&rec); err != nil || rec.CandidateID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid receipt"})
		return
	}
	if !dataset.VerifyUploadReceipt(s.cfg.PresignSecret, rec.CandidateID, rec.SHA256, rec.Size, rec.Signature) {
		s.m.Counter("stage2_bad_sig").Inc()
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "invalid upload receipt signature"})
		return
	}

	nowMs := time.Now().UnixMilli()
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.WorkTimeout)
	defer cancel()
	if s.feat.WriteBehind {
		if err := s.updateWriteBehind(ctx, rec.CandidateID, func(wb *db.WriteBehindRecord) {
			wb.CandidateID = rec.CandidateID
			wb.DocSHA256 = rec.SHA256
			wb.DocBytes = rec.Size
			if wb.Status == "" || wb.Status == db.StatusDraft {
				wb.Status = db.StatusUploaded
			}
			wb.UpdatedAtMs = nowMs
		}); err != nil {
			s.m.Counter("stage2_500").Inc()
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
	} else {
		if err := db.RecordUpload(ctx, s.cfg.DB, rec.CandidateID, rec.SHA256, rec.Size, nowMs); err != nil {
			s.m.Counter("stage2_500").Inc()
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
	}
	s.m.Counter("stage2_ok").Inc()
	writeJSON(w, http.StatusOK, map[string]any{"candidate_id": rec.CandidateID, "verified": true})
}

// Stage 3: POST /api/allocate-city
type allocateRequest struct {
	CandidateID int64  `json:"candidate_id"`
	Choices     [3]int `json:"choices"`
}

func (s *Server) handleAllocateCity(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.inflight.Add(1)
	defer func() {
		s.inflight.Add(-1)
		s.histQuota.Observe(time.Since(start))
	}()
	s.m.Counter("stage3_requests").Inc()

	if !s.acquireWorker(w, r) {
		return
	}
	defer s.releaseWorker()

	var req allocateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CandidateID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid allocate request"})
		return
	}
	nowMs := time.Now().UnixMilli()
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.WorkTimeout)
	defer cancel()

	var cityID int
	var err error
	switch s.feat.QuotaMode {
	case QuotaRowLock:
		cityID, err = db.AllocateCityRowLock(ctx, s.cfg.DB, req.CandidateID, req.Choices, nowMs)
	case QuotaCondSQL:
		cityID, err = db.AllocateCityConditionalSQL(ctx, s.cfg.DB, req.CandidateID, req.Choices, nowMs)
	case QuotaRedisLua:
		keys := []string{
			fmt.Sprintf("cand:%d:city", req.CandidateID),
			fmt.Sprintf("city:%d:rem", req.Choices[0]),
			fmt.Sprintf("city:%d:rem", req.Choices[1]),
			fmt.Sprintf("city:%d:rem", req.Choices[2]),
		}
		res, lerr := luaAllocateCity.Run(ctx, s.cfg.Redis, keys, req.Choices[0], req.Choices[1], req.Choices[2]).Int()
		if lerr != nil {
			err = lerr
		} else if res <= 0 {
			err = db.ErrNoSeatAvailable
		} else {
			cityID = res
			if s.feat.WriteBehind {
				err = s.updateWriteBehind(ctx, req.CandidateID, func(wb *db.WriteBehindRecord) {
					wb.CandidateID = req.CandidateID
					wb.AllocatedCity = cityID
					if wb.Status != db.StatusConfirmed {
						wb.Status = db.StatusPendingPayment
					}
					wb.UpdatedAtMs = nowMs
				})
			} else {
				err = db.RecordAllocatedCity(ctx, s.cfg.DB, req.CandidateID, cityID, nowMs)
			}
		}
	}

	if errors.Is(err, db.ErrNoSeatAvailable) {
		s.m.Counter("stage3_no_seat").Inc()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "no seat available", "allocated_city": 0})
		return
	}
	if err != nil {
		s.m.Counter("stage3_500").Inc()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}

	if cityID == req.Choices[0] {
		s.m.Counter("stage3_choice1_granted").Inc()
	} else if cityID == req.Choices[1] {
		s.m.Counter("stage3_choice2_granted").Inc()
	} else {
		s.m.Counter("stage3_choice3_granted").Inc()
	}
	s.m.Counter("stage3_ok").Inc()
	writeJSON(w, http.StatusOK, map[string]any{"candidate_id": req.CandidateID, "allocated_city": cityID})
}

// Stage 4: POST /api/payment/webhook
// WebhookPayload is sent by the payment gateway upon bank/UPI debit settlement.
type WebhookPayload struct {
	EventID     string `json:"event_id"`
	PaymentID   string `json:"payment_id"`
	CandidateID int64  `json:"candidate_id"`
	AmountINR   int    `json:"amount_inr"`
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.inflight.Add(1)
	defer func() {
		s.inflight.Add(-1)
		s.histWebhook.Observe(time.Since(start))
	}()
	s.m.Counter("webhook_requests").Inc()

	// In W0 and W1 (where WebhookInbox == false), payment callbacks share the main
	// application worker pool and are processed synchronously.
	// In W2-W5 (WebhookInbox == true), callbacks bypass the form/upload worker pool
	// and write straight to the idempotent inbox (or write-behind buffer in W5).
	if !s.feat.WebhookInbox {
		if !s.acquireWorker(w, r) {
			s.m.Counter("webhook_rejected_503").Inc()
			return
		}
		defer s.releaseWorker()
	}

	var p WebhookPayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.CandidateID <= 0 || p.EventID == "" || p.PaymentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid webhook payload"})
		return
	}
	nowMs := time.Now().UnixMilli()
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.WorkTimeout)
	defer cancel()

	if s.feat.WriteBehind {
		if err := s.updateWriteBehind(ctx, p.CandidateID, func(wb *db.WriteBehindRecord) {
			wb.CandidateID = p.CandidateID
			wb.Status = db.StatusConfirmed
			if wb.PaymentID == "" {
				wb.PaymentID = p.PaymentID
				wb.EventID = p.EventID
				wb.AmountINR = p.AmountINR
				wb.ConfirmedAtMs = nowMs
				wb.ConfirmedVia = "webhook_inbox"
			}
			wb.UpdatedAtMs = nowMs
		}); err != nil {
			s.m.Counter("webhook_500").Inc()
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		s.m.Counter("webhook_ok").Inc()
		writeJSON(w, http.StatusOK, map[string]any{"status": "queued_wb"})
		return
	}

	if s.feat.WebhookInbox {
		if err := db.EnqueueWebhookInbox(ctx, s.cfg.DB, p.EventID, p.PaymentID, p.CandidateID, p.AmountINR, nowMs); err != nil {
			s.m.Counter("webhook_500").Inc()
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		s.m.Counter("webhook_ok").Inc()
		writeJSON(w, http.StatusOK, map[string]any{"status": "inbox_recorded"})
		return
	}

	// Synchronous webhook confirmation (W0, W1).
	if err := db.ConfirmPaymentSync(ctx, s.cfg.DB, p.EventID, p.PaymentID, p.CandidateID, p.AmountINR, "webhook_sync", nowMs); err != nil {
		s.m.Counter("webhook_500").Inc()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	s.m.Counter("webhook_ok").Inc()
	writeJSON(w, http.StatusOK, map[string]any{"status": "confirmed_sync"})
}

// POST /api/reconcile accepts a batch of settled payment records from the
// periodic/post-surge fee reconciliation job (matching the NTA NIFTEE 2027
// fee reconciliation procedure [5]).
func (s *Server) handleReconcileBatch(w http.ResponseWriter, r *http.Request) {
	var items []WebhookPayload
	if err := json.NewDecoder(r.Body).Decode(&items); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid reconcile batch"})
		return
	}
	// First flush any pending write-behind or inbox items so reconciliation only
	// touches genuinely unconfirmed payments.
	s.flushAll(r.Context())

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	batch := make([]db.ReconcileItem, len(items))
	for i, p := range items {
		batch[i] = db.ReconcileItem{
			EventID:     p.EventID,
			PaymentID:   p.PaymentID,
			CandidateID: p.CandidateID,
			AmountINR:   p.AmountINR,
		}
	}
	reconciled, err := db.ReconcilePaymentBatch(ctx, s.cfg.DB, batch, time.Now().UnixMilli())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "reconciled": reconciled})
		return
	}
	s.m.Counter("reconciled_payments").Add(int64(reconciled))
	writeJSON(w, http.StatusOK, map[string]any{"reconciled": reconciled})
}

func (s *Server) handleFlushNow(w http.ResponseWriter, r *http.Request) {
	s.flushAll(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"flushed": true})
}

func (s *Server) handleReceipt(w http.ResponseWriter, r *http.Request) {
	cid, err := strconv.ParseInt(r.URL.Query().Get("candidate_id"), 10, 64)
	if err != nil || cid <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid candidate_id"})
		return
	}
	if s.feat.WriteBehind {
		sh := &s.wbShards[uint64(cid)&255]
		sh.mu.Lock()
		rec, ok := sh.dirty[cid]
		sh.mu.Unlock()
		if ok && rec.Status == db.StatusConfirmed {
			writeJSON(w, http.StatusOK, map[string]any{
				"candidate_id":    cid,
				"status":          rec.Status,
				"allocated_city":  rec.AllocatedCity,
				"payment_id":      rec.PaymentID,
				"confirmed_at_ms": rec.ConfirmedAtMs,
			})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var status string
	var city *int
	var payID *string
	var confMs *int64
	err = s.cfg.DB.QueryRow(ctx, `
		SELECT status, allocated_city, payment_id, confirmed_at_ms
		FROM applications WHERE candidate_id = $1`, cid).Scan(&status, &city, &payID, &confMs)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"candidate_id":    cid,
		"status":          status,
		"allocated_city":  city,
		"payment_id":      payID,
		"confirmed_at_ms": confMs,
	})
}

// luaPopWriteBehind atomically pops up to ARGV[1] dirty candidate records from
// the Redis write-behind buffer (KEYS[1] = wb:dirty set, KEYS[2] = wb:records hash).
var luaPopWriteBehind = redis.NewScript(`
local ids = redis.call("SPOP", KEYS[1], tonumber(ARGV[1]))
if not ids or #ids == 0 then
    return {}
end
local out = {}
for i = 1, #ids do
    local raw = redis.call("HGET", KEYS[2], ids[i])
    if raw then
        table.insert(out, raw)
    end
end
return out
`)

func (s *Server) updateWriteBehind(ctx context.Context, cid int64, fn func(*db.WriteBehindRecord)) error {
	sh := &s.wbShards[uint64(cid)&255]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	rec := sh.dirty[cid]
	// If not in local cache (e.g. after a portal container crash/restart), load from Redis.
	if rec.CandidateID == 0 && s.cfg.Redis != nil {
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		raw, err := s.cfg.Redis.HGet(rctx, "wb:records", strconv.FormatInt(cid, 10)).Bytes()
		cancel()
		if err == nil {
			_ = json.Unmarshal(raw, &rec)
		} else if !errors.Is(err, redis.Nil) {
			return fmt.Errorf("write-behind redis read: %w", err)
		}
	}
	fn(&rec)
	if s.cfg.Redis != nil {
		raw, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		pipe := s.cfg.Redis.Pipeline()
		idStr := strconv.FormatInt(cid, 10)
		pipe.HSet(wctx, "wb:records", idStr, raw)
		pipe.SAdd(wctx, "wb:dirty", idStr)
		_, perr := pipe.Exec(wctx)
		cancel()
		if perr != nil {
			return fmt.Errorf("write-behind redis write: %w", perr)
		}
	}
	sh.dirty[cid] = rec
	return nil
}

func (s *Server) flushWriteBehindOnce(ctx context.Context) int {
	var recs []db.WriteBehindRecord

	if s.cfg.Redis != nil {
		vals, err := luaPopWriteBehind.Run(ctx, s.cfg.Redis, []string{"wb:dirty", "wb:records"}, 1000).StringSlice()
		if err != nil || len(vals) == 0 {
			return 0
		}
		recs = make([]db.WriteBehindRecord, 0, len(vals))
		for _, raw := range vals {
			var r db.WriteBehindRecord
			if json.Unmarshal([]byte(raw), &r) == nil && r.CandidateID > 0 {
				recs = append(recs, r)
			}
		}
		if len(recs) == 0 {
			return 0
		}
	} else {
		for i := range s.wbShards {
			sh := &s.wbShards[i]
			sh.mu.Lock()
			for _, r := range sh.dirty {
				recs = append(recs, r)
			}
			sh.dirty = make(map[int64]db.WriteBehindRecord)
			sh.mu.Unlock()
		}
		if len(recs) == 0 {
			return 0
		}
	}

	start := time.Now()
	if err := db.FlushWriteBehindBatch(ctx, s.cfg.DB, recs); err != nil {
		s.m.Counter("write_behind_errors").Inc()
		for _, r := range recs {
			sh := &s.wbShards[uint64(r.CandidateID)&255]
			sh.mu.Lock()
			sh.dirty[r.CandidateID] = r
			sh.mu.Unlock()
			if s.cfg.Redis != nil {
				idStr := strconv.FormatInt(r.CandidateID, 10)
				_ = s.cfg.Redis.SAdd(ctx, "wb:dirty", idStr).Err()
			}
		}
		return 0
	}
	s.histBatch.Observe(time.Since(start))
	s.m.Counter("write_behind_batches").Inc()
	s.m.Counter("write_behind_rows").Add(int64(len(recs)))
	return len(recs)
}

func (s *Server) flushAll(ctx context.Context) {
	if s.feat.WriteBehind && s.cfg.DB != nil {
		for {
			fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			n := s.flushWriteBehindOnce(fctx)
			cancel()
			if n == 0 {
				break
			}
		}
	}
	if s.feat.WebhookInbox && !s.feat.WriteBehind && s.cfg.DB != nil {
		for {
			fctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			n, err := db.ProcessWebhookInboxBatch(fctx, s.cfg.DB, 512)
			cancel()
			if err != nil || n == 0 {
				break
			}
			s.m.Counter("inbox_processed").Add(int64(n))
		}
	}
}

func (s *Server) runInboxWorker() {
	defer s.wg.Done()
	t := time.NewTicker(s.cfg.InboxPollInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stopCh:
			s.flushAll(context.Background())
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			n, _ := db.ProcessWebhookInboxBatch(ctx, s.cfg.DB, 512)
			cancel()
			if n > 0 {
				s.m.Counter("inbox_processed").Add(int64(n))
			}
		}
	}
}

func (s *Server) runWriteBehindFlusher() {
	defer s.wg.Done()
	t := time.NewTicker(s.cfg.WriteBehindInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stopCh:
			s.flushAll(context.Background())
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			s.flushWriteBehindOnce(ctx)
			cancel()
		}
	}
}
