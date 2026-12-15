package interactions

import (
	"github.com/tidwall/gjson"
	"testing"
)

func TestInteractionsSystemTurnCompatibility(t *testing.T) {
	req := []byte(`{"system_instruction":"base","input":[{"role":"user","content":"hello"},{"role":"system","content":"one"},{"role":"system","content":"two"},{"role":"assistant","content":"hi"}]}`)
	legacy := gjson.ParseBytes(ConvertInteractionsRequestToClaude("claude-opus-4-6(high)", req, false))
	if legacy.Get("system.#").Int() != 3 || legacy.Get("system.2.text").String() != "two" || legacy.Get("messages.#").Int() != 2 {
		t.Fatalf("legacy request: %s", legacy.Raw)
	}
	modern := gjson.ParseBytes(ConvertInteractionsRequestToClaude("claude-opus-4-8", req, false))
	if modern.Get("messages.1.role").String() != "system" || modern.Get("messages.1.content.#").Int() != 2 || modern.Get("messages.2.role").String() != "assistant" {
		t.Fatalf("modern request: %s", modern.Raw)
	}
}
