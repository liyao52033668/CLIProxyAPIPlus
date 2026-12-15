package helps

import (
	"net/http"
	"testing"
	"time"
)

func TestParseQoderQueueSignal(t *testing.T) {
	t.Parallel()

	t.Run("structured nested JSON queue envelope", func(t *testing.T) {
		detail := `{"body":"{\"code\":\"10605\",\"isQueued\":true,\"queueType\":\"p1\",\"queueCount\":4,\"retryAfterSeconds\":45,\"serviceAvailable\":false}"}`
		sig, ok := ParseQoderQueueSignal(detail)
		if !ok {
			t.Fatal("expected queue signal to be parsed")
		}
		if !sig.Queued || sig.Code != "10605" || sig.QueueType != "p1" || sig.RetryAfterSeconds != 45 {
			t.Fatalf("unexpected signal: %+v", sig)
		}
		if sig.ServiceAvailable == nil || *sig.ServiceAvailable {
			t.Fatalf("ServiceAvailable = %v, want false", sig.ServiceAvailable)
		}
		if sig.QueueCount == nil || *sig.QueueCount != 4 {
			t.Fatalf("QueueCount = %v, want 4", sig.QueueCount)
		}
	})

	t.Run("truncated JSON with keyed 10605 and retryAfterSeconds", func(t *testing.T) {
		detail := `{"code":"10605","retryAfterSeconds":12,"msg":"RESOURCE_LIMIT...`
		sig, ok := ParseQoderQueueSignal(detail)
		if !ok || sig.Code != "10605" || sig.RetryAfterSeconds != 12 || sig.QueueType != "unknown" {
			t.Fatalf("unexpected signal = %+v, ok=%v", sig, ok)
		}
	})

	t.Run("rejects bare 10605 in unrelated request id or max_tokens", func(t *testing.T) {
		for _, detail := range []string{
			`{"request_id":"req-1060599","message":"internal error"}`,
			`{"message":"Range of max_tokens should be [1, 10605]"}`,
			`error trace 10605`,
		} {
			if sig, ok := ParseQoderQueueSignal(detail); ok {
				t.Fatalf("expected false positive rejected for %q, got %+v", detail, sig)
			}
		}
	})
}

func TestIsQoderSessionDeadAndLoginExpired(t *testing.T) {
	t.Parallel()

	t.Run("numeric code 105 on 403", func(t *testing.T) {
		if !IsQoderLoginExpiredResponse(http.StatusForbidden, []byte(`{"code":105,"message":"forbidden"}`)) {
			t.Fatal("expected numeric code 105 on 403 to be recognized as login expired")
		}
		if !IsQoderLoginExpiredResponse(http.StatusForbidden, []byte(`{"code":"105"}`)) {
			t.Fatal("expected string code 105 on 403 to be recognized as login expired")
		}
		if IsQoderLoginExpiredResponse(http.StatusBadRequest, []byte(`{"code":105}`)) {
			t.Fatal("code 105 without 403 should not match 403-only code-105 check")
		}
	})

	t.Run("case-insensitive login expired on any status", func(t *testing.T) {
		if !IsQoderSessionDead(`{"message":"Login Expired, please re-login"}`) {
			t.Fatal("expected case-insensitive Login Expired match")
		}
		if !IsQoderLoginExpiredResponse(http.StatusUnauthorized, []byte(`Login Expired`)) {
			t.Fatal("expected Login Expired to match on 401")
		}
	})

	t.Run("structured 12153 matches while bare 12153 does not", func(t *testing.T) {
		if !IsQoderSessionDead(`{"code":12153,"message":"session gone"}`) {
			t.Fatal("expected keyed numeric 12153 to match")
		}
		if !IsQoderSessionDead(`{"code":"12153","message":"session gone"}`) {
			t.Fatal("expected keyed string 12153 to match")
		}
		if IsQoderSessionDead(`{"request_id":"req-1215388","message":"ok"}`) {
			t.Fatal("bare 12153 inside request_id must not trigger session dead")
		}
	})
}

func TestIsQoderModelRejectionAndRequestFault(t *testing.T) {
	t.Parallel()

	raw := `{"code":"provider_error","message":"Cannot find model"}`
	if !IsQoderModelRejection(http.StatusBadRequest, raw) {
		t.Fatal("expected model rejection on 400")
	}
	if !IsQoderModelRejection(http.StatusNotFound, `{"error":{"type":"provider_error","message":"cannot find model foo"}}`) {
		t.Fatal("expected nested model rejection on 404")
	}
	if IsQoderModelRejection(http.StatusInternalServerError, raw) {
		t.Fatal("500 should not be classified as deterministic model rejection")
	}
	if !IsQoderRequestFault(http.StatusRequestEntityTooLarge, "too big") {
		t.Fatal("413 should be request fault")
	}
	if !IsQoderRequestFault(http.StatusBadRequest, `{"code":"invalid_parameter_error"}`) {
		t.Fatal("invalid_parameter_error should be request fault")
	}
	if !IsQoderContentPolicyRejected("DataInspectionFailed: inappropriate content") {
		t.Fatal("expected content policy match")
	}
}

func TestQoderTimeoutsVersionQuotaAndMaxTokens(t *testing.T) {
	t.Parallel()

	if !IsQoderImageConversionTimeout("image conversion timed out") {
		t.Fatal("expected image conversion timeout match")
	}
	if !IsQoderFirstTokenTimeout("upstream first token timeout") {
		t.Fatal("expected first token timeout match")
	}
	if !IsQoderVersionTooLow(430, "") || !IsQoderVersionTooLow(400, "version_too_low") {
		t.Fatal("expected version too low match")
	}

	kind, wait := QoderQuotaCooldown(http.StatusForbidden, `{"code":112,"message":"quota exhausted"}`)
	if kind != "exhausted" || wait != 30*time.Minute {
		t.Fatalf("112 quota = (%q, %v), want (exhausted, 30m)", kind, wait)
	}
	kind, wait = QoderQuotaCooldown(http.StatusForbidden, `{"code":"110","message":"Billing daily count exceeded"}`)
	if kind != "daily" || wait < time.Minute || wait > 6*time.Hour {
		t.Fatalf("110 quota = (%q, %v), want daily within [1m,6h]", kind, wait)
	}
	if kind, _ := QoderQuotaCooldown(http.StatusInternalServerError, `{"code":112}`); kind != "" {
		t.Fatalf("500 should not trigger quota cooldown, got %q", kind)
	}

	limit, ok := LearnQoderMaxTokensLimit(`Range of max_tokens should be [1, 8192]`)
	if !ok || limit != 8192 {
		t.Fatalf("LearnQoderMaxTokensLimit = (%d, %v), want (8192, true)", limit, ok)
	}
}
