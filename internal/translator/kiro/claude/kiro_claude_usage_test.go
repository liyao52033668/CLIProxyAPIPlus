package claude

import (
	"encoding/json"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

func TestBuildClaudeResponsePreservesCacheUsage(t *testing.T) {
	raw := BuildClaudeResponse("ok", nil, "claude-haiku-4-5", usage.Detail{
		InputTokens:         290,
		OutputTokens:        1,
		CacheReadTokens:     3822,
		CacheCreationTokens: 17,
	}, "end_turn")

	var payload map[string]interface{}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal Claude payload: %v", err)
	}
	usagePayload, ok := payload["usage"].(map[string]interface{})
	if !ok {
		t.Fatalf("usage missing: %#v", payload["usage"])
	}
	if usagePayload["input_tokens"].(float64) != 290 || usagePayload["output_tokens"].(float64) != 1 {
		t.Fatalf("input/output = %v/%v, want 290/1", usagePayload["input_tokens"], usagePayload["output_tokens"])
	}
	if usagePayload["cache_read_input_tokens"].(float64) != 3822 {
		t.Fatalf("cache_read_input_tokens = %v, want 3822", usagePayload["cache_read_input_tokens"])
	}
	if usagePayload["cache_creation_input_tokens"].(float64) != 17 {
		t.Fatalf("cache_creation_input_tokens = %v, want 17", usagePayload["cache_creation_input_tokens"])
	}
}

func TestBuildClaudeMessageDeltaEventPreservesCacheUsage(t *testing.T) {
	event := BuildClaudeMessageDeltaEvent("end_turn", usage.Detail{
		InputTokens:         290,
		OutputTokens:        1,
		CacheReadTokens:     3822,
		CacheCreationTokens: 17,
	})
	dataLine := ""
	for _, line := range splitLines(string(event)) {
		if len(line) > 6 && line[:5] == "data:" {
			dataLine = line[5:]
		}
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(dataLine), &payload); err != nil {
		t.Fatalf("unmarshal delta payload: %v", err)
	}
	usagePayload := payload["usage"].(map[string]interface{})
	if usagePayload["cache_read_input_tokens"].(float64) != 3822 {
		t.Fatalf("cache_read_input_tokens = %v, want 3822", usagePayload["cache_read_input_tokens"])
	}
	if usagePayload["cache_creation_input_tokens"].(float64) != 17 {
		t.Fatalf("cache_creation_input_tokens = %v, want 17", usagePayload["cache_creation_input_tokens"])
	}
}

func splitLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}
