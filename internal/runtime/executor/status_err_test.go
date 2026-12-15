package executor

import (
	"net/http"
	"testing"
	"time"
)

func TestStatusErrHeaders(t *testing.T) {
	durPtr := func(d time.Duration) *time.Duration { return &d }

	tests := []struct {
		name       string
		retryAfter *time.Duration
		wantNil    bool
		wantHeader string
	}{
		{name: "nil retryAfter returns nil headers", retryAfter: nil, wantNil: true},
		{name: "explicit zero preserves 0", retryAfter: durPtr(0), wantHeader: "0"},
		{name: "negative duration clamps to 0", retryAfter: durPtr(-2 * time.Second), wantHeader: "0"},
		{name: "positive sub-second rounds up to 1", retryAfter: durPtr(100 * time.Millisecond), wantHeader: "1"},
		{name: "positive 1ns rounds up to 1", retryAfter: durPtr(time.Nanosecond), wantHeader: "1"},
		{name: "fractional 1.9s rounds up to 2", retryAfter: durPtr(1900 * time.Millisecond), wantHeader: "2"},
		{name: "exact 2s stays 2", retryAfter: durPtr(2 * time.Second), wantHeader: "2"},
		{name: "large duration fits int64", retryAfter: durPtr(365 * 24 * time.Hour), wantHeader: "31536000"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			se := statusErr{code: http.StatusTooManyRequests, retryAfter: tt.retryAfter}
			got := se.Headers()
			if tt.wantNil {
				if got != nil {
					t.Fatalf("Headers() = %v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("Headers() = nil, want Retry-After=%q", tt.wantHeader)
			}
			if v := got.Get("Retry-After"); v != tt.wantHeader {
				t.Fatalf("Retry-After = %q, want %q", v, tt.wantHeader)
			}
		})
	}
}

func TestStatusErrFlagsAndAccessors(t *testing.T) {
	d := 5 * time.Second
	se := statusErr{
		code:               http.StatusBadRequest,
		msg:                "invalid payload",
		retryAfter:         &d,
		credentialScoped:   true,
		transientRateLimit: true,
		tosViolation:       true,
		transientTransport: true,
		requestScoped:      true,
	}
	if se.StatusCode() != http.StatusBadRequest {
		t.Fatalf("StatusCode() = %d, want 400", se.StatusCode())
	}
	if se.Error() != "invalid payload" {
		t.Fatalf("Error() = %q", se.Error())
	}
	if se.RetryAfter() == nil || *se.RetryAfter() != d {
		t.Fatalf("RetryAfter() = %v, want %v", se.RetryAfter(), d)
	}
	if !se.IsRequestScoped() || !se.IsCredentialScoped() || !se.IsTransientRateLimit() || !se.IsTransientTransport() || !se.IsTOSViolation() {
		t.Fatal("expected all boolean flags to report true")
	}

	emptyMsg := statusErr{code: http.StatusBadGateway}
	if emptyMsg.Error() != "status 502" {
		t.Fatalf("emptyMsg.Error() = %q, want %q", emptyMsg.Error(), "status 502")
	}
	if emptyMsg.IsRequestScoped() {
		t.Fatal("expected IsRequestScoped() = false by default")
	}
}
