// Package storage writes uploaded candidate documents to disk and provides the
// standalone presigned-URL object storage service used by designs W1-W5.
package storage

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/k144u/nocrashing/regbench/internal/dataset"
	"github.com/k144u/nocrashing/regbench/internal/metrics"
)

// DocPath returns the deterministic file path for a candidate's uploaded document.
func DocPath(dir string, candidateID int64) string {
	// Shard into 100 subdirectories so a single directory never holds 200k files.
	sub := fmt.Sprintf("%02d", candidateID%100)
	return filepath.Join(dir, sub, fmt.Sprintf("cand_%d.bin", candidateID))
}

// WriteDocument streams r to disk, computing its SHA-256 and byte length on the fly.
func WriteDocument(dir string, candidateID int64, r io.Reader, maxBytes int64) (string, int, error) {
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024 // 2 MB cap
	}
	path := DocPath(dir, candidateID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", 0, err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, maxBytes))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return "", 0, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return "", 0, closeErr
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), int(n), nil
}

// SignPresignedPUT creates an HMAC signature authorizing a direct PUT to objstore
// for candidateID until expMs.
func SignPresignedPUT(secret string, candidateID int64, expMs int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "PUT:%d:%d", candidateID, expMs)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyPresignedPUT checks the presigned PUT signature and expiration.
func VerifyPresignedPUT(secret string, candidateID int64, expMs int64, sig string, now time.Time) bool {
	if now.UnixMilli() > expMs {
		return false
	}
	want := SignPresignedPUT(secret, candidateID, expMs)
	return hmac.Equal([]byte(want), []byte(sig))
}

// UploadReceipt is returned by objstore after a direct presigned PUT completes.
type UploadReceipt struct {
	CandidateID int64  `json:"candidate_id"`
	SHA256      string `json:"sha256"`
	Size        int    `json:"size"`
	Signature   string `json:"signature"`
}

// Server is the standalone object storage HTTP service (W1-W5).
type Server struct {
	Dir    string
	Secret string
	m      *metrics.Registry
	hist   *metrics.Histogram
}

// NewServer creates an object storage server writing to dir.
func NewServer(dir, secret string) *Server {
	m := metrics.New("objstore")
	return &Server{
		Dir:    dir,
		Secret: secret,
		m:      m,
		hist:   m.Histogram("put"),
	}
}

// Routes returns the HTTP mux for objstore.
func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/upload", s.handlePut)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("/metrics", s.m.ServeMetrics)
	mux.HandleFunc("/stats", s.m.ServeStats)
	return mux
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	defer func() { s.hist.Observe(time.Since(start)) }()
	s.m.Counter("requests").Inc()

	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	cid, err1 := strconv.ParseInt(q.Get("candidate_id"), 10, 64)
	expMs, err2 := strconv.ParseInt(q.Get("exp"), 10, 64)
	sig := q.Get("sig")
	if err1 != nil || err2 != nil || cid <= 0 || !VerifyPresignedPUT(s.Secret, cid, expMs, sig, start) {
		s.m.Counter("rejected_auth").Inc()
		http.Error(w, `{"error":"invalid or expired presigned url"}`, http.StatusForbidden)
		return
	}

	shaHex, size, err := WriteDocument(s.Dir, cid, r.Body, 2*1024*1024)
	if err != nil {
		s.m.Counter("write_errors").Inc()
		http.Error(w, `{"error":"storage write failed"}`, http.StatusInternalServerError)
		return
	}
	s.m.Counter("uploads_ok").Inc()
	s.m.Counter("bytes_written").Add(int64(size))

	rec := UploadReceipt{
		CandidateID: cid,
		SHA256:      shaHex,
		Size:        size,
		Signature:   dataset.SignUploadReceipt(s.Secret, cid, shaHex, size),
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rec)
}
