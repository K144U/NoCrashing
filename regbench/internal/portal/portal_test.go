package portal

import "testing"

func TestFeaturesForLadder(t *testing.T) {
	// Verify that each design w0..w5 changes exactly one feature over the previous one.
	w0, err := FeaturesFor(DesignW0)
	if err != nil || w0.DirectUpload || w0.WebhookInbox || w0.QuotaMode != QuotaRowLock || w0.WriteBehind {
		t.Fatalf("unexpected W0 features: %+v, err=%v", w0, err)
	}
	w1, _ := FeaturesFor(DesignW1)
	if !w1.DirectUpload || w1.WebhookInbox || w1.QuotaMode != QuotaRowLock || w1.WriteBehind {
		t.Fatalf("unexpected W1 features: %+v", w1)
	}
	w2, _ := FeaturesFor(DesignW2)
	if !w2.DirectUpload || !w2.WebhookInbox || w2.QuotaMode != QuotaRowLock || w2.WriteBehind {
		t.Fatalf("unexpected W2 features: %+v", w2)
	}
	w3, _ := FeaturesFor(DesignW3)
	if !w3.DirectUpload || !w3.WebhookInbox || w3.QuotaMode != QuotaCondSQL || w3.WriteBehind {
		t.Fatalf("unexpected W3 features: %+v", w3)
	}
	w4, _ := FeaturesFor(DesignW4)
	if !w4.DirectUpload || !w4.WebhookInbox || w4.QuotaMode != QuotaRedisLua || w4.WriteBehind {
		t.Fatalf("unexpected W4 features: %+v", w4)
	}
	w5, _ := FeaturesFor(DesignW5)
	if !w5.DirectUpload || !w5.WebhookInbox || w5.QuotaMode != QuotaRedisLua || !w5.WriteBehind {
		t.Fatalf("unexpected W5 features: %+v", w5)
	}
}
