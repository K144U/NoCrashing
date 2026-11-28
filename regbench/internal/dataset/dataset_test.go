package dataset

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestCandidateDeterminismAndChoices(t *testing.T) {
	cfg := DefaultConfig()
	cdf := CityWeights(cfg.NumCities, cfg.ZipfAlpha)
	for id := int64(1); id <= 200; id++ {
		a := CandidateAt(cfg, id, cdf)
		b := CandidateAt(cfg, id, cdf)
		if a != b {
			t.Fatalf("candidate %d not deterministic: %+v vs %+v", id, a, b)
		}
		if a.Choice1 == a.Choice2 || a.Choice1 == a.Choice3 || a.Choice2 == a.Choice3 {
			t.Fatalf("candidate %d choices not distinct: %d, %d, %d", id, a.Choice1, a.Choice2, a.Choice3)
		}
		if a.Choice1 < 1 || a.Choice1 > cfg.NumCities {
			t.Fatalf("choice out of range: %d", a.Choice1)
		}
	}
}

func TestZipfSkewConcentratesTopCities(t *testing.T) {
	u := CityWeights(50, 0)
	z := CityWeights(50, 1.4)
	// Under alpha=1.4, top 3 cities should hold >50% of first-choice probability mass,
	// vs 6% under uniform.
	if u[2] > 0.07 {
		t.Fatalf("uniform top-3 CDF too high: %f", u[2])
	}
	if z[2] < 0.50 {
		t.Fatalf("zipf(1.4) top-3 CDF too low: %f", z[2])
	}
}

func TestDocPayloadHashAndReceipt(t *testing.T) {
	payload := BuildDocPayload(20261121, 42, 150*1024)
	if len(payload) != 150*1024 {
		t.Fatalf("unexpected payload length %d", len(payload))
	}
	sum := sha256.Sum256(payload)
	got := hex.EncodeToString(sum[:])
	want := ExpectedDocSHA256(20261121, 42, 150*1024)
	if got != want {
		t.Fatalf("sha256 mismatch: %s vs %s", got, want)
	}
	sig := SignUploadReceipt("secret-key", 42, want, len(payload))
	if !VerifyUploadReceipt("secret-key", 42, want, len(payload), sig) {
		t.Fatalf("valid upload receipt rejected")
	}
	if VerifyUploadReceipt("secret-key", 43, want, len(payload), sig) {
		t.Fatalf("forged candidateID accepted")
	}
}
