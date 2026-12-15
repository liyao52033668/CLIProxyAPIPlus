package executor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func withIsolatedCursorModelsCache(t *testing.T) {
	t.Helper()
	cursorModelsCacheMu.Lock()
	previous := cursorModelsCache
	cursorModelsCache = make(map[string]cursorModelsCacheEntry)
	cursorModelsCacheMu.Unlock()
	t.Cleanup(func() {
		cursorModelsCacheMu.Lock()
		cursorModelsCache = previous
		cursorModelsCacheMu.Unlock()
	})
}

func TestCursorModelsOrFallbackColdStartUsesFallback(t *testing.T) {
	withIsolatedCursorModelsCache(t)

	got := cursorModelsOrFallback("cold-start")
	if len(got) == 0 {
		t.Fatal("expected non-empty hardcoded fallback")
	}
	if len(got) != len(GetCursorFallbackModels()) {
		t.Fatalf("fallback len = %d, want %d", len(got), len(GetCursorFallbackModels()))
	}
}

func TestCacheCursorModelsReturnsIndependentSnapshot(t *testing.T) {
	withIsolatedCursorModelsCache(t)

	original := []*registry.ModelInfo{{ID: "m1", DisplayName: "Original", SupportedEndpoints: []string{"/chat/completions"}}}
	cacheCursorModels("auth-1", original)

	// Mutating the caller's slice must not affect the cached snapshot.
	original[0].DisplayName = "Mutated"
	original[0].SupportedEndpoints[0] = "/mutated"

	cached := cursorModelsOrFallback("auth-1")
	if len(cached) != 1 || cached[0].ID != "m1" {
		t.Fatalf("cached = %+v, want single m1 entry", cached)
	}
	if cached[0].DisplayName != "Original" {
		t.Fatalf("cached DisplayName = %q, want Original", cached[0].DisplayName)
	}
	if cached[0].SupportedEndpoints[0] != "/chat/completions" {
		t.Fatalf("cached endpoint = %q, want /chat/completions", cached[0].SupportedEndpoints[0])
	}

	// Mutating the returned copy must not affect the cache either.
	cached[0].DisplayName = "CalledMutated"
	again := cursorModelsOrFallback("auth-1")
	if again[0].DisplayName != "Original" {
		t.Fatalf("second read DisplayName = %q, want Original", again[0].DisplayName)
	}
}

func TestCursorModelsCacheIsPerAuth(t *testing.T) {
	withIsolatedCursorModelsCache(t)

	cacheCursorModels("auth-a", []*registry.ModelInfo{{ID: "model-a"}})
	if got := cursorModelsOrFallback("auth-b"); len(got) != len(GetCursorFallbackModels()) {
		t.Fatalf("auth-b should see fallback, got %d models", len(got))
	}
	if got := cursorModelsOrFallback("auth-a"); len(got) != 1 || got[0].ID != "model-a" {
		t.Fatalf("auth-a = %+v, want model-a", got)
	}
}

func TestCursorModelsCacheEmptyAuthIDDoesNotFallBackToGlobal(t *testing.T) {
	withIsolatedCursorModelsCache(t)

	cacheCursorModels("", []*registry.ModelInfo{{ID: "ignored"}})
	if got := cursorModelsOrFallback(""); len(got) != len(GetCursorFallbackModels()) {
		t.Fatalf("empty auth id should not cache, got %d models", len(got))
	}
}

// TestPrepareCursorNonStreamRequestFlattensTurns guards the fix for the
// deterministic multi-message non-stream failure: Execute never attaches a
// checkpoint, so structured turns must be flattened into UserText before the
// Run request is encoded (#183).
func TestPrepareCursorNonStreamRequestFlattensTurns(t *testing.T) {
	payload := []byte(`{"model":"cursor-test-model","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"Hello."},` +
		`{"role":"user","content":"capital of France?"}]}`)
	parsed := parseOpenAIRequest(payload)
	if len(parsed.Turns) == 0 {
		t.Fatal("expected parsed turns before flatten")
	}
	prepareCursorNonStreamRequest(parsed)
	if len(parsed.Turns) != 0 {
		t.Fatalf("turns = %d, want 0 after flatten", len(parsed.Turns))
	}
	if !strings.Contains(parsed.UserText, "hi") || !strings.Contains(parsed.UserText, "Hello.") {
		t.Fatalf("flattened UserText = %q, want conversation transcript", parsed.UserText)
	}

	// Encoding the flattened request must carry the transcript in UserText
	// rather than structured turns.
	params := buildRunRequestParams("cursor-test-model", parsed, "conv-1", nil)
	if params.UserText == "" || len(params.Turns) != 0 {
		t.Fatalf("wire params userText=%q turns=%d, want flattened transcript only", params.UserText, len(params.Turns))
	}
}

func TestPrepareCursorNonStreamRequestSingleMessageIsNoop(t *testing.T) {
	payload := []byte(`{"model":"cursor-test-model","messages":[{"role":"user","content":"hello"}]}`)
	parsed := parseOpenAIRequest(payload)
	before := parsed.UserText
	prepareCursorNonStreamRequest(parsed)
	if parsed.UserText != before || len(parsed.Turns) != 0 {
		t.Fatalf("single-message request changed: userText=%q turns=%d", parsed.UserText, len(parsed.Turns))
	}
}

func TestCloneCursorModelInfoDeepCopiesAllFields(t *testing.T) {
	pf, peak, valley := 1.5, 2.0, 0.5
	qoderEnabled := true
	webSearch := true
	orig := &registry.ModelInfo{
		ID:                  "m-deep",
		ContextWindows:      []int{128000, 200000},
		ContextWindowLabels: []string{"128k", "200k"},
		ReasoningEfforts:    []string{"low", "high"},
		Thinking:            &registry.ThinkingSupport{Levels: []string{"low"}, Modes: []string{"persistent"}},
		PriceFactor:         &pf,
		QoderEnabled:        &qoderEnabled,
		PriceFactorPeak:     &peak,
		PriceFactorValley:   &valley,
		NativeCapabilities:  &registry.NativeCapabilities{WebSearch: &webSearch},
	}

	cloned := cloneCursorModelInfo(orig)

	// Mutate every slice and pointer on the original.
	orig.ContextWindows[0] = 999
	orig.ContextWindowLabels[0] = "mut"
	orig.ReasoningEfforts[0] = "mut"
	orig.Thinking.Levels[0] = "mut"
	orig.Thinking.Modes[0] = "mut"
	*orig.PriceFactor = 99
	*orig.QoderEnabled = false
	*orig.PriceFactorPeak = 99
	*orig.PriceFactorValley = 99
	*orig.NativeCapabilities.WebSearch = false

	if cloned.ContextWindows[0] != 128000 || cloned.ContextWindowLabels[0] != "128k" {
		t.Fatalf("context windows mutated: %v %v", cloned.ContextWindows, cloned.ContextWindowLabels)
	}
	if cloned.ReasoningEfforts[0] != "low" || cloned.Thinking.Levels[0] != "low" || cloned.Thinking.Modes[0] != "persistent" {
		t.Fatalf("thinking/efforts mutated: %+v %v", cloned.Thinking, cloned.ReasoningEfforts)
	}
	if *cloned.PriceFactor != 1.5 || !*cloned.QoderEnabled || *cloned.PriceFactorPeak != 2.0 || *cloned.PriceFactorValley != 0.5 || !*cloned.NativeCapabilities.WebSearch {
		t.Fatalf("pointer fields mutated: pf=%v qe=%v peak=%v valley=%v ws=%v",
			*cloned.PriceFactor, *cloned.QoderEnabled, *cloned.PriceFactorPeak, *cloned.PriceFactorValley, *cloned.NativeCapabilities.WebSearch)
	}
}

func TestPrepareCursorNonStreamRequestFlattensToolResultsWithoutTurns(t *testing.T) {
	parsed := &parsedOpenAIRequest{
		UserText: "summarize the output",
		ToolResults: []toolResultInfo{
			{ToolCallId: "call_1", Content: "result-body"},
		},
	}
	prepareCursorNonStreamRequest(parsed)
	if len(parsed.ToolResults) != 0 {
		t.Fatalf("ToolResults len = %d, want 0 after flatten", len(parsed.ToolResults))
	}
	if !strings.Contains(parsed.UserText, "call_1") || !strings.Contains(parsed.UserText, "result-body") {
		t.Fatalf("UserText = %q, want flattened tool result", parsed.UserText)
	}
}

func TestFetchCursorModelsEmptyTokenIgnoresAndEvictsStaleCache(t *testing.T) {
	withIsolatedCursorModelsCache(t)

	cacheCursorModels("auth-revoked", []*registry.ModelInfo{{ID: "live-model-only"}})
	auth := &cliproxyauth.Auth{ID: "auth-revoked"}

	got := FetchCursorModels(context.Background(), auth, nil)
	if len(got) != len(GetCursorFallbackModels()) {
		t.Fatalf("FetchCursorModels(empty token) len = %d, want fallback len %d", len(got), len(GetCursorFallbackModels()))
	}
	if after := cursorModelsOrFallback("auth-revoked"); len(after) != len(GetCursorFallbackModels()) {
		t.Fatalf("stale cache entry was not evicted for tokenless auth, got len %d", len(after))
	}
}

func TestCursorModelsCacheBoundedEviction(t *testing.T) {
	withIsolatedCursorModelsCache(t)

	total := cursorModelsCacheMaxEntries + 10
	for i := range total {
		cacheCursorModels(fmt.Sprintf("auth-%d", i), []*registry.ModelInfo{{ID: fmt.Sprintf("m-%d", i)}})
	}

	cursorModelsCacheMu.Lock()
	size := len(cursorModelsCache)
	cursorModelsCacheMu.Unlock()
	if size != cursorModelsCacheMaxEntries {
		t.Fatalf("cache size = %d, want bounded max %d", size, cursorModelsCacheMaxEntries)
	}
}
