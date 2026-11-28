package portal

import (
	"crypto/sha256"
	"time"
)

// WorkCost models the CPU a typical registration portal spends validating form
// inputs, checking session state, and rendering responses on top of database
// and storage I/O. Zero is allowed.
type WorkCost struct {
	iters int
}

var burnBuf = make([]byte, 1024)

func burnOnce() { sha256.Sum256(burnBuf) }

// NewWorkCost calibrates the number of SHA-256 iterations corresponding to cost.
func NewWorkCost(cost time.Duration) WorkCost {
	if cost <= 0 {
		return WorkCost{}
	}
	start := time.Now()
	n := 0
	var elapsed time.Duration
	for elapsed < 25*time.Millisecond {
		for i := 0; i < 100; i++ {
			burnOnce()
		}
		n += 100
		elapsed = time.Since(start)
	}
	if elapsed <= 0 {
		return WorkCost{iters: int(cost / time.Microsecond)}
	}
	return WorkCost{iters: int(float64(n) * float64(cost) / float64(elapsed))}
}

// Spend performs the calibrated CPU work.
func (w WorkCost) Spend() {
	for i := 0; i < w.iters; i++ {
		burnOnce()
	}
}

// Iterations reports the calibrated iteration count.
func (w WorkCost) Iterations() int { return w.iters }
