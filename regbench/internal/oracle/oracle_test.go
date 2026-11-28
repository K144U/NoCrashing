package oracle

import (
	"math"
	"testing"
)

func TestKendallTauOrder(t *testing.T) {
	asc := []int64{10, 20, 30, 40, 50}
	if tau := KendallTauOrder(asc); math.Abs(tau-1.0) > 1e-9 {
		t.Fatalf("expected tau=1.0 for monotonic order, got %f", tau)
	}
	desc := []int64{50, 40, 30, 20, 10}
	if tau := KendallTauOrder(desc); math.Abs(tau+1.0) > 1e-9 {
		t.Fatalf("expected tau=-1.0 for reverse order, got %f", tau)
	}
}
