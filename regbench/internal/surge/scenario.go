// Package surge implements the open-loop registration deadline load generator,
// the mock external payment gateway (with 5 s webhook timeout, spaced retries,
// and periodic fee reconciliation), and per-stage latency/outcome recording.
package surge

import (
	"math"
	"math/rand/v2"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/k144u/nocrashing/regbench/internal/dataset"
)

// Scenario defines a registration deadline surge workload.
type Scenario struct {
	Name    string         `json:"name" yaml:"name"`
	Dataset dataset.Config `json:"dataset" yaml:"dataset"`
	Surge   SurgeConfig    `json:"surge" yaml:"surge"`
	Gateway GatewayConfig  `json:"gateway" yaml:"gateway"`
}

// SurgeConfig controls the open-loop arrival rate profile leading up to the deadline.
type SurgeConfig struct {
	Shape              string  `json:"shape" yaml:"shape"`                             // "deadline" (default) or "constant"
	Arrivals           string  `json:"arrivals" yaml:"arrivals"`                       // "poisson" (default) or "even"
	DurationS          float64 `json:"duration_s" yaml:"duration_s"`                   // active arrival window up to deadline (e.g. 90 s)
	WarmupS            float64 `json:"warmup_s" yaml:"warmup_s"`                       // initial ramp toward peak (e.g. 20 s)
	PeakWindowS        float64 `json:"peak_window_s" yaml:"peak_window_s"`             // sustained peak before deadline (e.g. 20 s)
	PostDeadlineGraceS float64 `json:"post_deadline_grace_s" yaml:"post_deadline_grace_s"` // grace window after deadline for webhook retries & reconciliation (e.g. 35 s)
	ReqTimeoutMs       int     `json:"req_timeout_ms" yaml:"req_timeout_ms"`           // per-stage HTTP client timeout (default 10000 ms)
}

// GatewayConfig controls the external payment gateway's settlement delay,
// webhook timeout (5 s per Razorpay [16]), retry schedule (2, 10, 30 s per
// Cashfree [17] ratios), and periodic reconciliation interval (per NTA [5]).
type GatewayConfig struct {
	FeeINR            int       `json:"fee_inr" yaml:"fee_inr"`
	BankDelayMinMs    int       `json:"bank_delay_min_ms" yaml:"bank_delay_min_ms"`
	BankDelayMaxMs    int       `json:"bank_delay_max_ms" yaml:"bank_delay_max_ms"`
	WebhookTimeoutMs  int       `json:"webhook_timeout_ms" yaml:"webhook_timeout_ms"`
	WebhookRetriesS   []float64 `json:"webhook_retries_s" yaml:"webhook_retries_s"`
	ReconcileEveryS   float64   `json:"reconcile_every_s" yaml:"reconcile_every_s"`
}

// DefaultScenario returns the standard 90 s registration deadline scenario.
func DefaultScenario() Scenario {
	return Scenario{
		Name:    "paper",
		Dataset: dataset.DefaultConfig(),
		Surge: SurgeConfig{
			Shape:              "deadline",
			Arrivals:           "poisson",
			DurationS:          90,
			WarmupS:            20,
			PeakWindowS:        25,
			PostDeadlineGraceS: 35,
			ReqTimeoutMs:       10000,
		},
		Gateway: GatewayConfig{
			FeeINR:           1000,
			BankDelayMinMs:   1000,
			BankDelayMaxMs:   2500,
			WebhookTimeoutMs: 5000,
			WebhookRetriesS:  []float64{2, 10, 30},
			ReconcileEveryS:  15,
		},
	}
}

// LoadScenario reads a YAML scenario file and fills missing defaults.
func LoadScenario(path string) (Scenario, error) {
	sc := DefaultScenario()
	if path == "" {
		return sc, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return sc, err
	}
	if err := yaml.Unmarshal(raw, &sc); err != nil {
		return sc, err
	}
	if sc.Surge.DurationS <= 0 {
		sc.Surge.DurationS = 90
	}
	if sc.Surge.ReqTimeoutMs <= 0 {
		sc.Surge.ReqTimeoutMs = 10000
	}
	if sc.Gateway.WebhookTimeoutMs <= 0 {
		sc.Gateway.WebhookTimeoutMs = 5000
	}
	if len(sc.Gateway.WebhookRetriesS) == 0 {
		sc.Gateway.WebhookRetriesS = []float64{2, 10, 30}
	}
	return sc, nil
}

// RateAt returns the instantaneous arrival rate (candidates/s) at t seconds into
// the surge (0 <= t <= DurationS), scaled to peakRate.
//
// For "constant", rate is always peakRate.
// For "deadline", the rate rises from 20% of peak during the early window to
// 100% of peakRate during the final crunch before the deadline, then drops off
// slightly in the last few seconds.
func (s SurgeConfig) RateAt(t, peakRate float64) float64 {
	if t < 0 || t > s.DurationS || peakRate <= 0 {
		return 0
	}
	if s.Shape == "constant" {
		return peakRate
	}
	// Deadline-rush curve: climbs from 0.25*peak at t=0 to 1.0*peak over
	// [0, DurationS - PeakWindowS], holds 1.0*peak during the peak window,
	// and tapers in the final 5 s before the deadline closes.
	rampEnd := s.DurationS - s.PeakWindowS
	if rampEnd <= 5 {
		return peakRate
	}
	if t < rampEnd {
		frac := t / rampEnd
		return peakRate * (0.25 + 0.75*math.Pow(frac, 1.3))
	}
	if t <= s.DurationS-5 {
		return peakRate
	}
	rem := (s.DurationS - t) / 5.0
	return peakRate * (0.4 + 0.6*rem)
}

// GenerateArrivalOffsets produces sorted candidate arrival times (durations from t=0)
// using thinning of a non-homogeneous Poisson process (or even spacing).
func GenerateArrivalOffsets(seed uint64, s SurgeConfig, peakRate float64, maxCandidates int) []time.Duration {
	if peakRate <= 0 || s.DurationS <= 0 {
		return nil
	}
	rng := rand.New(rand.NewPCG(seed, 0xCAFEBABE20261121))
	var out []time.Duration
	var t float64
	for {
		var dt float64
		if s.Arrivals == "even" {
			dt = 1.0 / peakRate
		} else {
			dt = rng.ExpFloat64() / peakRate
		}
		t += dt
		if t > s.DurationS {
			break
		}
		r := s.RateAt(t, peakRate)
		if s.Arrivals == "even" || rng.Float64() <= r/peakRate {
			out = append(out, time.Duration(t*float64(time.Second)))
			if maxCandidates > 0 && len(out) >= maxCandidates {
				break
			}
		}
	}
	return out
}
