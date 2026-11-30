package misc

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScrubProxyAndFingerprintHeaders(t *testing.T) {
	t.Run("nil request is safe", func(t *testing.T) {
		ScrubProxyAndFingerprintHeaders(nil)
	})

	t.Run("strips stainless wildcard and fingerprint headers while keeping safe headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "https://example.com/v1/messages", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "antigravity/1.0")

		req.Header.Set("X-Forwarded-For", "1.2.3.4")
		req.Header.Set("X-Title", "SomeClient")
		req.Header.Set("X-Fingerprint", "fp-123")
		req.Header.Set("X-Goog-Safety-Level", "high")
		req.Header.Set("X-Client-Trace-Id", "trace-xyz")
		req.Header.Set("Referer", "https://app.example.com")

		// Dynamic X-Stainless-* headers: standard, unbounded custom suffixes, mixed case.
		req.Header.Set("X-Stainless-Lang", "js")
		req.Header.Set("X-Stainless-Retry-Count", "2")
		req.Header["x-stainless-custom-header"] = []string{"custom-val"}
		req.Header.Set("X-Stainless-Helper-Method", "buildHeaders")

		ScrubProxyAndFingerprintHeaders(req)

		for _, header := range []string{
			"X-Forwarded-For", "X-Title", "X-Fingerprint", "X-Goog-Safety-Level",
			"X-Client-Trace-Id", "Referer",
		} {
			if got := req.Header.Get(header); got != "" {
				t.Fatalf("%s = %q, want removed", header, got)
			}
		}
		for header := range req.Header {
			if len(header) >= 12 && strings.EqualFold(header[:12], "x-stainless-") {
				t.Fatalf("%s survived the scrub", header)
			}
		}
		if got := req.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("Authorization = %q, want kept", got)
		}
		if got := req.Header.Get("User-Agent"); got != "antigravity/1.0" {
			t.Fatalf("User-Agent = %q, want kept", got)
		}
	})
}
