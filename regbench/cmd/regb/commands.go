package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/k144u/nocrashing/regbench/internal/db"
	"github.com/k144u/nocrashing/regbench/internal/portal"
	"github.com/k144u/nocrashing/regbench/internal/storage"
	"github.com/k144u/nocrashing/regbench/internal/surge"
)

func runPortal(args []string) error {
	fs := flag.NewFlagSet("portal", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "HTTP listen address")
	design := fs.String("design", portal.DesignW0, "design (w0, w1, w2, w3, w4, w5)")
	dsn := fs.String("dsn", "postgres://regb:regb@postgres:5432/regb", "PostgreSQL DSN")
	dbConns := fs.Int("db-max-conns", 16, "max PostgreSQL pool connections")
	redisAddr := fs.String("redis", "", "Redis address (host:port) for W4-W5")
	uploadDir := fs.String("upload-dir", "/data/uploads", "upload directory for W0")
	objStorePublic := fs.String("objstore-public", "/objstore", "public base URL/path for presigned PUT in W1-W5")
	secret := fs.String("secret", "regbench-secret-2026", "HMAC secret for presigned URLs and receipts")
	maxWorkers := fs.Int("max-workers", 256, "max concurrent application workers")
	maxQueue := fs.Int("max-queue", 4096, "max requests queued waiting for a worker")
	formCost := fs.Duration("form-cost", 2*time.Millisecond, "simulated framework/validation CPU cost per form write")
	wbInterval := fs.Duration("wb-interval", 50*time.Millisecond, "write-behind batch flush interval for W5")
	inboxInterval := fs.Duration("inbox-interval", 25*time.Millisecond, "async webhook inbox poll interval for W2-W4")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()

	pool, err := db.Open(ctx, *dsn, *dbConns)
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer pool.Close()

	var rdb *redis.Client
	if *redisAddr != "" {
		rdb = redis.NewClient(&redis.Options{Addr: *redisAddr, PoolSize: 128})
		defer rdb.Close()
	}

	srv, err := portal.New(portal.Config{
		Design:              *design,
		DB:                  pool,
		Redis:               rdb,
		UploadDir:           *uploadDir,
		ObjStorePublic:      *objStorePublic,
		PresignSecret:       *secret,
		MaxWorkers:          *maxWorkers,
		MaxQueue:            *maxQueue,
		FormCost:            portal.NewWorkCost(*formCost),
		WriteBehindInterval: *wbInterval,
		InboxPollInterval:   *inboxInterval,
	})
	if err != nil {
		return err
	}
	if err := srv.InitRedisQuotas(ctx); err != nil {
		log.Printf("warning: InitRedisQuotas: %v", err)
	}
	srv.StartBackground()
	defer srv.Close()

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = httpSrv.Shutdown(sctx)
	}()
	log.Printf("regb portal listening on %s (design=%s, workers=%d, db_conns=%d, wb=%s)",
		*addr, *design, *maxWorkers, *dbConns, *wbInterval)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func runObjStore(args []string) error {
	fs := flag.NewFlagSet("objstore", flag.ExitOnError)
	addr := fs.String("addr", ":8081", "HTTP listen address")
	dir := fs.String("upload-dir", "/data/uploads", "directory for stored object files")
	secret := fs.String("secret", "regbench-secret-2026", "HMAC secret shared with portal")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()

	srv := storage.NewServer(*dir, *secret)
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = httpSrv.Shutdown(sctx)
	}()
	log.Printf("regb objstore listening on %s (dir=%s)", *addr, *dir)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func runInitDB(args []string) error {
	fs := flag.NewFlagSet("initdb", flag.ExitOnError)
	dsn := fs.String("dsn", "postgres://regb:regb@postgres:5432/regb", "PostgreSQL DSN")
	redisAddr := fs.String("redis", "", "optional Redis address to flush and seed city quotas")
	uploadDir := fs.String("upload-dir", "/data/uploads", "upload directory to clean")
	scenarioFile := fs.String("scenario", "", "optional scenario YAML file to take dataset config from")
	dsCfg := datasetFlags(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *scenarioFile != "" {
		sc, err := surge.LoadScenario(*scenarioFile)
		if err != nil {
			return err
		}
		*dsCfg = sc.Dataset
	}

	ctx, cancel := signalContext()
	defer cancel()

	pool, err := db.Open(ctx, *dsn, 4)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := db.InitSchema(ctx, pool, *dsCfg); err != nil {
		return err
	}

	if *uploadDir != "" {
		_ = os.RemoveAll(*uploadDir)
		_ = os.MkdirAll(*uploadDir, 0o755)
	}

	if *redisAddr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: *redisAddr})
		defer rdb.Close()
		if err := rdb.FlushAll(ctx).Err(); err != nil {
			return fmt.Errorf("redis flushall: %w", err)
		}
		rows, err := pool.Query(ctx, `SELECT city_id, capacity FROM exam_cities`)
		if err != nil {
			return err
		}
		pipe := rdb.Pipeline()
		for rows.Next() {
			var cid, cap int
			if err := rows.Scan(&cid, &cap); err != nil {
				rows.Close()
				return err
			}
			pipe.Set(ctx, fmt.Sprintf("city:%d:rem", cid), cap, 0)
		}
		rows.Close()
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
	}

	log.Printf("initialized regbench schema: candidates=%d cities=%d seats=%d zipf=%.2f doc_bytes=%d",
		dsCfg.Candidates, dsCfg.NumCities, dsCfg.TotalSeats, dsCfg.ZipfAlpha, dsCfg.DocBytes)
	return nil
}

func runSurge(args []string) error {
	fs := flag.NewFlagSet("surge", flag.ExitOnError)
	scenarioPath := fs.String("scenario", "", "scenario YAML file")
	target := fs.String("target", "http://nginx:8080", "target registration portal base URL")
	peak := fs.Float64("peak", 50.0, "peak arrival rate (candidates/s)")
	outDir := fs.String("out", "/runs/adhoc/load", "output directory for summary.json and CSVs")
	dsn := fs.String("dsn", "postgres://regb:regb@postgres:5432/regb", "PostgreSQL DSN for post-run 4-invariant oracle")
	uploadDir := fs.String("upload-dir", "/data/uploads", "upload directory for I4 document verification")
	zipfOverride := fs.Float64("zipf-alpha", -1, "override dataset.zipf_alpha when >= 0")
	docBytesOverride := fs.Int("doc-bytes", 0, "override dataset.doc_bytes when > 0")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	sc, err := surge.LoadScenario(*scenarioPath)
	if err != nil {
		return err
	}
	if *zipfOverride >= 0 {
		sc.Dataset.ZipfAlpha = *zipfOverride
	}
	if *docBytesOverride > 0 {
		sc.Dataset.DocBytes = *docBytesOverride
	}

	ctx, cancel := signalContext()
	defer cancel()

	dbPool, err := db.Open(ctx, *dsn, 4)
	if err != nil {
		log.Printf("warning: oracle DB connection unavailable (%v); skipping DB audit", err)
	} else {
		defer dbPool.Close()
	}

	log.Printf("starting regbench surge: scenario=%s target=%s peak=%.1f/s zipf=%.2f doc=%dB",
		sc.Name, *target, *peak, sc.Dataset.ZipfAlpha, sc.Dataset.DocBytes)
	sum, err := surge.Execute(ctx, surge.RunConfig{
		Scenario:  sc,
		TargetURL: *target,
		PeakRate:  *peak,
		OutDir:    *outDir,
		DBPool:    dbPool,
		UploadDir: *uploadDir,
	})
	if err != nil {
		return err
	}
	log.Printf("surge finished: arrived=%d stage3_ok=%d debited=%d confirmed_by_deadline=%d (%.1f%%) unmatched_after_reconcile=%d invariants_hold=%v",
		sum.CandidatesArrived, sum.Stage3OK, sum.PaymentsDebited, sum.ConfirmedByDeadline,
		sum.ConfirmedByDeadlineShare*100, sum.Oracle.UnmatchedAfterReconciliation, sum.Oracle.AllInvariantsHold)
	return nil
}

func runCalibrate(args []string) error {
	fs := flag.NewFlagSet("calibrate", flag.ExitOnError)
	scenarioPath := fs.String("scenario", "", "scenario YAML file")
	target := fs.String("target", "http://nginx:8080", "target base URL")
	dsn := fs.String("dsn", "postgres://regb:regb@postgres:5432/regb", "PostgreSQL DSN")
	uploadDir := fs.String("upload-dir", "/data/uploads", "upload directory")
	outFile := fs.String("out", "/runs/calibration/w0/capacity.json", "output JSON file")
	startRate := fs.Float64("start", 50.0, "starting peak arrival rate (candidates/s)")
	stepRate := fs.Float64("step", 25.0, "rate increment per step")
	maxRate := fs.Float64("max", 450.0, "maximum rate to test")
	stepDurS := fs.Float64("step-duration", 0.0, "optional override for duration_s (0 uses exact scenario deadline surge)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	sc, err := surge.LoadScenario(*scenarioPath)
	if err != nil {
		return err
	}
	if *stepDurS > 0 {
		sc.Surge.Shape = "constant"
		sc.Surge.DurationS = *stepDurS
		sc.Surge.PostDeadlineGraceS = 10.0
	}

	ctx, cancel := signalContext()
	defer cancel()

	pool, err := db.Open(ctx, *dsn, 4)
	if err != nil {
		return err
	}
	defer pool.Close()

	best := *startRate
	type stepResult struct {
		Rate                     float64 `json:"rate"`
		ConfirmedByDeadlineShare float64 `json:"confirmed_by_deadline_share"`
		Stage3OKShare            float64 `json:"stage3_ok_share"`
		Stage3P99Ms              float64 `json:"stage3_p99_ms"`
		WebhookTimeoutShare      float64 `json:"webhook_timeout_share"`
		Pass                     bool    `json:"pass"`
	}
	var steps []stepResult

	for r := *startRate; r <= *maxRate; r += *stepRate {
		if err := db.InitSchema(ctx, pool, sc.Dataset); err != nil {
			return err
		}
		sum, err := surge.Execute(ctx, surge.RunConfig{
			Scenario:  sc,
			TargetURL: *target,
			PeakRate:  r,
			DBPool:    pool,
			UploadDir: *uploadDir,
		})
		if err != nil {
			return err
		}
		s3Share := 0.0
		if sum.CandidatesArrived > 0 {
			s3Share = float64(sum.Stage3OK) / float64(sum.CandidatesArrived)
		}
		pass := s3Share >= 0.99 &&
			sum.ConfirmedByDeadlineShare >= 0.99 &&
			sum.Stage1P99Ms <= 2000 &&
			sum.Stage2P99Ms <= 2000 &&
			sum.Stage3P99Ms <= 2000 &&
			sum.WebhookTimeoutShare <= 0.01 &&
			!sum.Generator.Saturated
		steps = append(steps, stepResult{
			Rate:                     r,
			ConfirmedByDeadlineShare: sum.ConfirmedByDeadlineShare,
			Stage3OKShare:            s3Share,
			Stage3P99Ms:              sum.Stage3P99Ms,
			WebhookTimeoutShare:      sum.WebhookTimeoutShare,
			Pass:                     pass,
		})
		log.Printf("calibrate rate=%.1f/s: stage3_ok=%.1f%% confirmed_by_deadline=%.1f%% p99(s1=%.0fms s2=%.0fms s3=%.0fms wh_ok=%.0fms) wh_to=%.2f%% pass=%v",
			r, s3Share*100, sum.ConfirmedByDeadlineShare*100, sum.Stage1P99Ms, sum.Stage2P99Ms, sum.Stage3P99Ms, sum.WebhookOKP99Ms, sum.WebhookTimeoutShare*100, pass)
		if pass {
			best = r
		} else {
			break
		}
	}

	if *outFile != "" {
		_ = os.MkdirAll(filepath.Dir(*outFile), 0o755)
		raw, _ := json.MarshalIndent(map[string]any{
			"capacity_candidates_per_s": best,
			"steps":                     steps,
		}, "", "  ")
		if err := os.WriteFile(*outFile, raw, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func runFetch(args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ExitOnError)
	timeout := fs.Duration("timeout", 3*time.Second, "HTTP timeout")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: regb fetch [-timeout 2s] <url>")
	}
	client := &http.Client{Timeout: *timeout}
	resp, err := client.Get(fs.Arg(0))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}
