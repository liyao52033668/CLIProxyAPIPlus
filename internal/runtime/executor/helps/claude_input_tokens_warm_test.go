package helps

import (
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// TestClaudeInputTokenStateWarmsInBackground verifies the estimate is computed
// once, up front, and reused instead of being recomputed on the hot path.
func TestClaudeInputTokenStateWarmsInBackground(t *testing.T) {
	payload := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("hello world ", 200) + `"}]}`)
	state := NewClaudeInputTokenState(sdktranslator.FormatClaude, sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, payload)
	if state.warm == nil {
		t.Fatal("an enabled state must start a background estimate")
	}

	first, errFirst := state.estimate()
	if errFirst != nil {
		t.Fatalf("estimate: %v", errFirst)
	}
	second, errSecond := state.estimate()
	if errSecond != nil {
		t.Fatalf("second estimate: %v", errSecond)
	}
	if first != second {
		t.Fatalf("estimates differ: %d vs %d", first, second)
	}
	if first <= 0 {
		t.Fatalf("estimate = %d, want a positive count", first)
	}
}

// TestClaudeInputTokenStateSkipsWarmupWhenDisabled keeps the untranslated path
// free of background work.
func TestClaudeInputTokenStateSkipsWarmupWhenDisabled(t *testing.T) {
	state := NewClaudeInputTokenState(sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAI, []byte(`{}`))
	if state.warm != nil {
		t.Fatal("a disabled state must not start a background estimate")
	}
	if !state.handled {
		t.Fatal("a disabled state is already handled")
	}
}
