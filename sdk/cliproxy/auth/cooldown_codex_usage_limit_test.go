package auth

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

const codexUsageLimitTestBody = `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":1795734131,"eligible_promo":null,"limit_window_minutes":300,"resets_in_seconds":8223}}`

func TestModelCooldownReportsCodexUsageLimit(t *testing.T) {
	for _, tt := range []struct {
		name  string
		cause string
	}{
		{name: "error envelope", cause: codexUsageLimitTestBody},
		{name: "prefixed cause", cause: `status 429: {"error":{"type":"usage_limit_reached","plan_type":"plus"}}`},
		{name: "top-level type", cause: `{"type":"usage_limit_reached","plan_type":"plus"}`},
		{name: "body.error envelope", cause: `{"body":{"error":{"type":"usage_limit_reached"}}}`},
		{name: "response.error envelope", cause: `{"response":{"error":{"type":"usage_limit_reached"}}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := time.Now().Unix()
			err := newModelCooldownErrorWithCause("gpt-6.2-sol", "", 2*time.Hour, errors.New(tt.cause))
			body := gjson.Parse(err.Error()).Get("error")
			if got := body.Get("code").String(); got != "model_cooldown" {
				t.Fatalf("error.code = %q, want model_cooldown kept", got)
			}
			if got := body.Get("type").String(); got != "usage_limit_reached" {
				t.Fatalf("error.type = %q, want usage_limit_reached", got)
			}
			resetsAt := body.Get("resets_at").Int()
			if resetsAt < before+7200 || resetsAt > time.Now().Unix()+7200 {
				t.Fatalf("error.resets_at = %d, want now+7200", resetsAt)
			}
			if got := body.Get("resets_in_seconds").Int(); got != 7200 {
				t.Fatalf("error.resets_in_seconds = %d, want 7200", got)
			}
			if got := err.Headers().Get("Retry-After"); got != "7200" {
				t.Fatalf("Retry-After = %q, want 7200 kept", got)
			}
		})
	}
}

func TestModelCooldownWithoutCodexUsageLimitUnchanged(t *testing.T) {
	for _, tt := range []struct {
		name    string
		resetIn time.Duration
		cause   error
	}{
		{name: "no cause", resetIn: 2 * time.Hour},
		{name: "other upstream error", resetIn: 2 * time.Hour, cause: errors.New(`{"error":{"type":"server_error","message":"usage limit reached on a dependency"}}`)},
		{name: "not JSON", resetIn: 2 * time.Hour, cause: errors.New("usage_limit_reached")},
		{name: "short cooldown", resetIn: 4 * time.Minute, cause: errors.New(codexUsageLimitTestBody)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := newModelCooldownErrorWithCause("gpt-6.2-sol", "", tt.resetIn, tt.cause)
			body := gjson.Parse(err.Error()).Get("error")
			if body.Get("type").Exists() || body.Get("resets_at").Exists() {
				t.Fatalf("body = %s, want no usage-limit fields", err.Error())
			}
		})
	}
}

func TestModelCooldownIsReportedAsModelCooldown(t *testing.T) {
	err := newModelCooldownError("gpt-6.2-sol", "codex", time.Minute)
	var marker interface{ IsModelCooldown() bool }
	if !errors.As(err, &marker) || marker == nil || !marker.IsModelCooldown() {
		t.Fatal("modelCooldownError must satisfy the IsModelCooldown marker")
	}
	cause := errors.New("upstream body")
	if wrapped := newModelCooldownErrorWithCause("m", "", time.Minute, cause); !errors.Is(wrapped, cause) {
		t.Fatal("Unwrap must expose the upstream cause")
	}
}

func TestModelCooldownBodyStaysValidJSON(t *testing.T) {
	err := newModelCooldownError("gpt-6.2-sol", "codex", 30*time.Minute)
	var payload map[string]any
	if errUnmarshal := json.Unmarshal([]byte(err.Error()), &payload); errUnmarshal != nil {
		t.Fatalf("cooldown body is not valid JSON: %v", errUnmarshal)
	}
	if !strings.Contains(err.Error(), "cooling down") {
		t.Fatalf("body = %s, want the cooling-down message", err.Error())
	}
}

// TestClaudePoolCooldownEmitsUnifiedHeaders covers the first 429 of an
// exhausted Claude pool: without Anthropic's unified headers Claude Code reads
// it as a transient throttle instead of a usage limit with a reset time.
func TestClaudePoolCooldownEmitsUnifiedHeaders(t *testing.T) {
	signals := map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
		"Anthropic-Ratelimit-Unified-5h-Reset":  "1795734131",
		"Anthropic-Ratelimit-Unified-7d-Status": "allowed",
		"Retry-After":                           "60",
	}
	err := newModelCooldownErrorForCandidates("claude-opus-5-5", "claude", 30*time.Minute, nil, signals)
	headers := err.Headers()

	if got := headers.Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
		t.Fatalf("unified status = %q, want rejected", got)
	}
	reset, errParse := strconv.ParseInt(headers.Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64)
	if errParse != nil || reset < time.Now().Unix()+1700 {
		t.Fatalf("unified reset = %q, want roughly now+30m", headers.Get("Anthropic-Ratelimit-Unified-Reset"))
	}
	if got := headers.Get("Anthropic-Ratelimit-Unified-5h-Status"); got != "rejected" {
		t.Fatalf("5h status = %q, want the upstream signal forwarded", got)
	}
	// Non unified headers from the snapshot must not travel with the pool 429.
	if got := headers.Get("Retry-After"); got != "1800" {
		t.Fatalf("Retry-After = %q, want the pool deadline", got)
	}
}

// TestNonClaudePoolCooldownSkipsUnifiedHeaders keeps other providers untouched.
func TestNonClaudePoolCooldownSkipsUnifiedHeaders(t *testing.T) {
	err := newModelCooldownErrorForCandidates("gpt-6.2-sol", "codex", 30*time.Minute, nil, map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected"})
	headers := err.Headers()
	if got := headers.Get("Anthropic-Ratelimit-Unified-Status"); got != "" {
		t.Fatalf("unified status = %q, want absent for codex", got)
	}
}
