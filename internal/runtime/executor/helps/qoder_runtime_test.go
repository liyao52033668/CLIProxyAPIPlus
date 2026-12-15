package helps

import (
	"context"
	"testing"
	"time"
)

func TestQoderQueueFinalBudget(t *testing.T) {
	q := QoderQueueConfig{mode: "wait", MaxRounds: 1, maxWait: 180 * time.Second, budget: 180 * time.Second}
	if _, ok := q.WaitDuration(0, 0, 180*time.Second); ok {
		t.Fatal("wait exceeds max")
	}
	if _, ok := q.WaitDuration(0, time.Second, 179*time.Second); ok {
		t.Fatal("wait exceeds budget")
	}
	if d, ok := q.WaitDuration(0, 0, 179*time.Second); !ok || d != 180*time.Second {
		t.Fatal("boundary rejected")
	}
}
func TestQoderPacingRelease(t *testing.T) {
	g := qoderPacingGate{inFlight: map[string]int{}, lastAt: map[string]time.Time{}}
	release, err := g.acquire(context.Background(), "a", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := g.acquire(ctx, "a", 1, 0); err == nil {
		t.Fatal("concurrent request admitted")
	}
	release()
	release()
	if len(g.inFlight)+len(g.lastAt) != 0 {
		t.Fatal("idle state retained")
	}
}
func TestRetryDelayIgnoresTimeout(t *testing.T) {
	if d, _ := ParseRetryDelayWithHeaders(nil, []byte(`{"error":{"message":"timed out after 60s"}}`), time.Now()); d != nil {
		t.Fatal(d)
	}
}
