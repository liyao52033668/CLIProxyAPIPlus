package executor

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// TestApplyClaudeHeadersPreservesNativeCodeHeaders covers issue #7066: a real
// Claude Code client sends these headers on every request, and dropping them
// makes proxied traffic look unlike a direct client.
func TestApplyClaudeHeadersPreservesNativeCodeHeaders(t *testing.T) {
	cfg := &config.Config{}
	stabilize := true
	cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile = &stabilize

	incoming := http.Header{}
	incoming.Set("User-Agent", "claude-cli/2.1.321 (external, cli)")
	incoming.Set("x-claude-code-sandy-plover", "native-state")
	incoming.Set("anthropic-dispatch-id", "11111111-2222-4333-8444-555555555555")
	incoming.Set("X-Claude-Code-Prompt-Id", "66666666-7777-4888-8999-aaaaaaaaaaaa")
	incoming.Set("Anthropic-Usage-Limit", "test-limit")

	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	auth := &cliproxyauth.Auth{ID: "native-header-test", Provider: "claude", Attributes: map[string]string{"api_key": "sk-test"}}
	applyClaudeHeaders(req, auth, "sk-test", false, nil, cfg, incoming, []byte(`{"model":"claude-opus-5-5"}`))

	for header, want := range map[string]string{
		"X-Claude-Code-Sandy-Plover": "native-state",
		"Anthropic-Dispatch-Id":      "11111111-2222-4333-8444-555555555555",
		"X-Claude-Code-Prompt-Id":    "66666666-7777-4888-8999-aaaaaaaaaaaa",
		"Anthropic-Usage-Limit":      "test-limit",
	} {
		if got := req.Header.Get(header); got != want {
			t.Fatalf("%s = %q, want %q", header, got, want)
		}
	}
}

// TestForwardNativeClaudeCodeHeadersSkipsAbsentValues keeps callers that do not
// send the headers byte-identical, so the proxy never invents native markers.
func TestForwardNativeClaudeCodeHeadersSkipsAbsentValues(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	incoming := http.Header{}
	incoming.Set("User-Agent", "claude-cli/2.1.321 (external, cli)")

	forwardNativeClaudeCodeHeaders(req, incoming)

	for _, header := range nativeClaudeCodePassthroughHeaders {
		if got := req.Header.Get(header); got != "" {
			t.Fatalf("%s = %q, want absent", header, got)
		}
	}
}
