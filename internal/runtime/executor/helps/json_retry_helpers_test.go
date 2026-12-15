package helps

import (
	"net/http"
	"testing"
	"time"
)

func TestParseRetryDelay(t *testing.T) {
	t.Run("extracts RetryInfo from object", func(t *testing.T) {
		body := []byte(`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12s"}]}}`)
		got, err := ParseRetryDelay(body)
		if err != nil || got == nil || *got != 12*time.Second {
			t.Fatalf("ParseRetryDelay() = (%v, %v), want 12s", got, err)
		}
	})

	t.Run("extracts RetryInfo from array-wrapped Google RPC error", func(t *testing.T) {
		body := []byte(`[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"25s"}]}}]`)
		got, err := ParseRetryDelay(body)
		if err != nil || got == nil || *got != 25*time.Second {
			t.Fatalf("ParseRetryDelay(array) = (%v, %v), want 25s", got, err)
		}
	})

	t.Run("extracts ErrorInfo quotaResetDelay from response.error", func(t *testing.T) {
		body := []byte(`{"response":{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"45s"}}]}}}`)
		got, err := ParseRetryDelay(body)
		if err != nil || got == nil || *got != 45*time.Second {
			t.Fatalf("ParseRetryDelay(response.error) = (%v, %v), want 45s", got, err)
		}
	})

	t.Run("extracts LocalizedMessage retry duration", func(t *testing.T) {
		body := []byte(`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","message":"Please retry in 1m30s"}]}}`)
		got, err := ParseRetryDelay(body)
		if err != nil || got == nil || *got != 90*time.Second {
			t.Fatalf("ParseRetryDelay(LocalizedMessage) = (%v, %v), want 90s", got, err)
		}
	})

	t.Run("preserves explicit zero delay", func(t *testing.T) {
		body := []byte(`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`)
		got, err := ParseRetryDelay(body)
		if err != nil || got == nil || *got != 0 {
			t.Fatalf("ParseRetryDelay(0s) = (%v, %v), want 0s", got, err)
		}
	})
}

func TestParseGoogleMessageRetryDuration_AllowZero(t *testing.T) {
	if got := parseGoogleMessageRetryDuration("quota will reset after 0s.", false); got != nil {
		t.Fatalf("allowZero=false returned %v for legacy 0s, want nil", *got)
	}
	if got := parseGoogleMessageRetryDuration("quota will reset after 0m0s.", false); got != nil {
		t.Fatalf("allowZero=false returned %v for legacy 0m0s, want nil", *got)
	}
	if got := parseGoogleMessageRetryDuration("Please retry after 0s", false); got != nil {
		t.Fatalf("allowZero=false returned %v for retry after 0s, want nil", *got)
	}
	if got := parseGoogleMessageRetryDuration("quota will reset after 0s.", true); got == nil || *got != 0 {
		t.Fatalf("allowZero=true returned %v, want 0s", got)
	}
	if got := parseGoogleMessageRetryDuration("quota will reset after 1h2m3s.", false); got == nil || *got != time.Hour+2*time.Minute+3*time.Second {
		t.Fatalf("got = %v, want 1h2m3s", got)
	}
}

func TestMaxRetryDelayWithHeaders(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Run("takes max across structured JSON hints and header", func(t *testing.T) {
		headers := http.Header{"Retry-After": []string{"15"}}
		body := []byte(`[{"error":{"message":"Please retry in 10s","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"5s"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"40s"}}]}}]`)
		got := MaxRetryDelayWithHeaders(headers, body, now)
		if got == nil || *got != 40*time.Second {
			t.Fatalf("MaxRetryDelayWithHeaders() = %v, want 40s", got)
		}
	})

	t.Run("ignores bare after duration and unrelated raw JSON fields", func(t *testing.T) {
		body := []byte(`{"error":{"message":"upstream timed out after 60s"},"debug":"failed retry after 90s"}`)
		got := MaxRetryDelayWithHeaders(nil, body, now)
		if got != nil {
			t.Fatalf("MaxRetryDelayWithHeaders() = %v, want nil (must not scan raw JSON or bare 'after')", *got)
		}
	})

	t.Run("scans plain-text error body when not JSON", func(t *testing.T) {
		got := MaxRetryDelayWithHeaders(nil, []byte("rate limit exceeded, please retry after 30s"), now)
		if got == nil || *got != 30*time.Second {
			t.Fatalf("MaxRetryDelayWithHeaders(plain text) = %v, want 30s", got)
		}
		if gotFalse := MaxRetryDelayWithHeaders(nil, []byte("request timed out after 60s"), now); gotFalse != nil {
			t.Fatalf("MaxRetryDelayWithHeaders(plain text timeout) = %v, want nil", *gotFalse)
		}
	})

	t.Run("falls back to HTTP-date Retry-After", func(t *testing.T) {
		headers := http.Header{"Retry-After": []string{now.Add(20 * time.Second).Format(http.TimeFormat)}}
		got := MaxRetryDelayWithHeaders(headers, nil, now)
		if got == nil || *got != 20*time.Second {
			t.Fatalf("MaxRetryDelayWithHeaders(HTTP-date) = %v, want 20s", got)
		}
	})
}

func TestParseRetryDelayWithHeaders(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	headers := http.Header{"Retry-After": []string{"0"}}
	got, err := ParseRetryDelayWithHeaders(headers, []byte(`{"error":{"message":"generic"}}`), now)
	if err != nil || got == nil || *got != 0 {
		t.Fatalf("ParseRetryDelayWithHeaders(Retry-After: 0) = (%v, %v), want 0s", got, err)
	}
}

func TestDeleteJSONField(t *testing.T) {
	out := DeleteJSONField([]byte(`{"a":1,"b":2}`), "a")
	if string(out) != `{"b":2}` {
		t.Fatalf("DeleteJSONField() = %s, want {\"b\":2}", out)
	}
}
