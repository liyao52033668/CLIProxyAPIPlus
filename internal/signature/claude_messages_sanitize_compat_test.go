package signature

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestSanitizeClaudeMessagesForClaudeUpstreamPreservesEmptyThinkingInCompatMode(t *testing.T) {
	input := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":""}]}]}`)

	withoutCompat, _ := SanitizeClaudeMessagesForClaudeUpstream(input, "deepseek-v4")
	if gjson.GetBytes(withoutCompat, "messages.0.content.#").Int() != 0 {
		t.Fatalf("default sanitizer preserved empty thinking: %s", withoutCompat)
	}

	withCompat, _ := SanitizeClaudeMessagesForClaudeUpstream(input, "deepseek-v4", true)
	part := gjson.GetBytes(withCompat, "messages.0.content.0")
	if part.Get("type").String() != "thinking" || part.Get("signature").String() != "" {
		t.Fatalf("compat sanitizer dropped empty thinking: %s", withCompat)
	}
}

func TestSanitizeClaudeMessagesForClaudeUpstreamPreservesOpaqueThinkingSignatureInCompatMode(t *testing.T) {
	input := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"reason","signature":"opaque-deepseek-id"}]}]}`)

	withoutCompat, _ := SanitizeClaudeMessagesForClaudeUpstream(input, "deepseek-v4")
	if gjson.GetBytes(withoutCompat, "messages.0.content.0.signature").String() != "" {
		t.Fatalf("default sanitizer preserved opaque signature: %s", withoutCompat)
	}

	withCompat, _ := SanitizeClaudeMessagesForClaudeUpstream(input, "deepseek-v4", true)
	part := gjson.GetBytes(withCompat, "messages.0.content.0")
	if part.Get("type").String() != "thinking" || part.Get("signature").String() != "opaque-deepseek-id" {
		t.Fatalf("compat sanitizer dropped opaque signature: %s", withCompat)
	}
}

func TestStripClaudeToolUseSignatureFields(t *testing.T) {
	// Block with provenance fields and extra_content.google.thought_signature should have all stripped and empty objects removed.
	withSig := gjson.Parse(`{"type":"tool_use","id":"toolu_1","name":"search","input":{"q":"go"},"signature":"sig1","thoughtSignature":"ts1","thought_signature":"ts2","model":"gemini-3","extra_content":{"google":{"thought_signature":"gsig"}}}`)
	cleaned, changed := stripClaudeToolUseSignatureFields(withSig)
	if !changed {
		t.Fatal("expected stripClaudeToolUseSignatureFields to report changed=true")
	}
	parsed := gjson.Parse(cleaned)
	for _, field := range []string{"signature", "thoughtSignature", "thought_signature", "model", "extra_content"} {
		if parsed.Get(field).Exists() {
			t.Fatalf("expected %q to be stripped, got %s", field, cleaned)
		}
	}
	if parsed.Get("name").String() != "search" || parsed.Get("input.q").String() != "go" {
		t.Fatalf("tool payload mutated unexpectedly: %s", cleaned)
	}

	// Block without extra_content or provenance fields should stay untouched with changed=false.
	plain := gjson.Parse(`{"type":"tool_use","id":"toolu_2","name":"read","input":{"path":"a.go"}}`)
	unchanged, wasChanged := stripClaudeToolUseSignatureFields(plain)
	if wasChanged || unchanged != plain.Raw {
		t.Fatalf("expected plain tool_use to stay untouched, changed=%v raw=%s", wasChanged, unchanged)
	}
}
