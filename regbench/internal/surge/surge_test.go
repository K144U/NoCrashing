package surge

import "testing"

func TestGenerateArrivalOffsets(t *testing.T) {
	sc := DefaultScenario()
	offs := GenerateArrivalOffsets(20261121, sc.Surge, 100.0, 50000)
	if len(offs) < 4000 || len(offs) > 9500 {
		t.Fatalf("unexpected arrival count for 90s peak=100/s: %d", len(offs))
	}
	for i := 1; i < len(offs); i++ {
		if offs[i] < offs[i-1] {
			t.Fatalf("arrival offsets not monotonic at %d", i)
		}
	}
}
