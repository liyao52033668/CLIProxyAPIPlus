package helps

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestFingerprintAntigravityRequestIgnoresVolatileEnvelopeFields(t *testing.T) {
	payloadA := []byte(`{
		"project": "proj-a",
		"requestId": "agent/1/100/t1/2",
		"request": {
			"sessionId": "-111",
			"systemInstruction": {"parts": [{"text": "sys"}]},
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {"temperature": 0.2}
		}
	}`)
	payloadB := []byte(`{
		"project": "proj-b",
		"requestId": "agent/2/999/t2/5",
		"request": {
			"sessionId": "-999",
			"systemInstruction": {"parts": [{"text": "sys"}]},
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {"temperature": 0.2}
		}
	}`)
	payloadDiff := []byte(`{
		"project": "proj-a",
		"requestId": "agent/1/100/t1/2",
		"request": {
			"systemInstruction": {"parts": [{"text": "different-sys"}]},
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {"temperature": 0.2}
		}
	}`)

	keyA := FingerprintAntigravityRequest("auth-1", "gemini-2.5-pro", payloadA)
	keyB := FingerprintAntigravityRequest("auth-1", "gemini-2.5-pro", payloadB)
	if keyA != keyB {
		t.Fatalf("expected identical fingerprint for identical semantic content, got %q vs %q", keyA, keyB)
	}

	keyDiffContent := FingerprintAntigravityRequest("auth-1", "gemini-2.5-pro", payloadDiff)
	if keyA == keyDiffContent {
		t.Fatalf("expected different fingerprint when systemInstruction changes")
	}

	keyDiffAuth := FingerprintAntigravityRequest("auth-2", "gemini-2.5-pro", payloadA)
	if keyA == keyDiffAuth {
		t.Fatalf("expected different fingerprint when authID changes")
	}
}

func TestAntigravity429GuardBackoffAndExpiry(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	guard := NewAntigravity429Guard(func() time.Time { return now })
	key := "test-key"

	if _, _, blocked := guard.Check(key); blocked {
		t.Fatalf("expected unblocked initially")
	}

	// Strike 1: recorded without blocking yet, so one retry can still proceed.
	d1, s1 := guard.Remember(key, nil)
	if d1 != 0 || s1 != 1 {
		t.Fatalf("strike 1 = (%v, %d), want (0, 1)", d1, s1)
	}
	if _, _, blocked := guard.Check(key); blocked {
		t.Fatalf("expected unblocked after strike 1")
	}

	// Strike 2: default 2m block.
	d2, s2 := guard.Remember(key, nil)
	if d2 != 2*time.Minute || s2 != 2 {
		t.Fatalf("strike 2 = (%v, %d), want (2m, 2)", d2, s2)
	}
	if rem, strikes, blocked := guard.Check(key); !blocked || rem != 2*time.Minute || strikes != 2 {
		t.Fatalf("Check after strike 2 = (%v, %d, %v), want (2m, 2, true)", rem, strikes, blocked)
	}

	now = now.Add(2 * time.Minute)
	if _, _, blocked := guard.Check(key); blocked {
		t.Fatalf("expected block to expire at 2m")
	}

	// Strike 3 inside the strike window doubles the block to 4m.
	d3, s3 := guard.Remember(key, nil)
	if d3 != 4*time.Minute || s3 != 3 {
		t.Fatalf("strike 3 = (%v, %d), want (4m, 3)", d3, s3)
	}

	// An explicit retryAfter wins but is capped at 30m.
	longRetry := 90 * time.Minute
	d4, s4 := guard.Remember(key, &longRetry)
	if d4 != 30*time.Minute || s4 != 4 {
		t.Fatalf("strike 4 with 90m retryAfter = (%v, %d), want (30m, 4)", d4, s4)
	}
}

func TestAntigravity429GuardExpiresAfterStrikeWindow(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	guard := NewAntigravity429Guard(func() time.Time { return now })
	key := "window-key"

	guard.Remember(key, nil)
	now = now.Add(2 * antigravity429RefusalStrikeWindow)
	if _, strikes := guard.Remember(key, nil); strikes != 1 {
		t.Fatalf("strikes after the window = %d, want the counter reset to 1", strikes)
	}
}

func TestBuildAntigravityRefusalReplayErrorIsRequestScoped(t *testing.T) {
	err := BuildAntigravityRefusalReplayError(90*time.Second, 3)
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %v, want 429", err)
	}
	var scoped interface{ IsRequestScoped() bool }
	if !errors.As(err, &scoped) || !scoped.IsRequestScoped() {
		t.Fatal("refusal must be request scoped so healthy credentials are not cooled down")
	}
	var retry interface{ RetryAfter() *time.Duration }
	if !errors.As(err, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != 90*time.Second {
		t.Fatalf("RetryAfter = %v, want 90s", retry.RetryAfter())
	}
	if unused := guardEntryCount(); unused != 0 {
		t.Fatalf("unexpected extra guard entries: %d", unused)
	}
}

// guardEntryCount keeps the default guard observable without exposing its map.
func guardEntryCount() int {
	DefaultAntigravity429Guard.mu.Lock()
	defer DefaultAntigravity429Guard.mu.Unlock()
	return len(DefaultAntigravity429Guard.entries)
}

// TestFingerprintAntigravityRequestRequiresAuthID keeps the guard scoped to one
// credential: without an identity every account would share a bucket.
func TestFingerprintAntigravityRequestRequiresAuthID(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	if key := FingerprintAntigravityRequest("", "gemini-2.5-pro", payload); key != "" {
		t.Fatalf("fingerprint without auth id = %q, want empty", key)
	}
	if key := FingerprintAntigravityRequest("auth-1", "gemini-2.5-pro", payload); key == "" {
		t.Fatal("fingerprint with auth id must not be empty")
	}
}
