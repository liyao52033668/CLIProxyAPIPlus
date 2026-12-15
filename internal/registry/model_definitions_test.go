package registry

import (
	"slices"
	"testing"
)

func TestGeminiVertexModelsUseProductionReleaseIDs(t *testing.T) {
	releaseIDs := []string{
		"gemini-3-pro",
		"gemini-3-flash",
		"gemini-3.1-pro",
		"gemini-3.1-flash-image",
		"gemini-3.1-flash-lite",
		"gemini-3-pro-image",
	}
	found := make(map[string]bool, len(releaseIDs))
	for _, model := range GetGeminiVertexModels() {
		if model == nil {
			continue
		}
		for _, releaseID := range releaseIDs {
			if model.ID == releaseID {
				found[releaseID] = true
			}
		}
	}
	for _, releaseID := range releaseIDs {
		if !found[releaseID] {
			t.Fatalf("Vertex models do not contain %q", releaseID)
		}
	}
}

func TestGetStaticModelDefinitionsByChannelSupportsKimiAndKimiAI(t *testing.T) {
	for _, channel := range []string{"kimi", "kimi-ai", "kimi.ai", "kimi.com"} {
		models := GetStaticModelDefinitionsByChannel(channel)
		if len(models) == 0 {
			t.Fatalf("GetStaticModelDefinitionsByChannel(%s) returned no models", channel)
		}
	}
}

func TestGetKimiModelsIncludesK3FinalEntry(t *testing.T) {
	models := GetKimiModels()
	model := findModelInfo(models, "kimi-k3")
	if model == nil {
		t.Fatal("expected kimi-k3 in GetKimiModels()")
	}
	if model.Type != "kimi" {
		t.Fatalf("type = %q, want kimi", model.Type)
	}
	if model.ContextLength != 1048576 {
		t.Fatalf("context_length = %d, want 1048576", model.ContextLength)
	}
	if model.MaxCompletionTokens != 65536 {
		t.Fatalf("max_completion_tokens = %d, want 65536", model.MaxCompletionTokens)
	}
	assertKimiLevelOnlyThinking(t, model, []string{"low", "high", "max"})

	// kimi-k3-256k is the reduced-quota 256K context variant of kimi-k3.
	variant := findModelInfo(models, "kimi-k3-256k")
	if variant == nil {
		t.Fatal("expected kimi-k3-256k in GetKimiModels()")
	}
	if variant.ContextLength != 262144 {
		t.Fatalf("kimi-k3-256k context_length = %d, want 262144", variant.ContextLength)
	}
	if variant.MaxCompletionTokens != 65536 {
		t.Fatalf("kimi-k3-256k max_completion_tokens = %d, want 65536", variant.MaxCompletionTokens)
	}
	assertKimiLevelOnlyThinking(t, variant, []string{"low", "high", "max"})

	if findModelInfo(models, "kimi-k3[1m]") != nil {
		t.Fatal("kimi-k3[1m] should not exist in final Kimi registry")
	}
}

// assertKimiLevelOnlyThinking verifies a Kimi model exposes level-only thinking
// support: no numeric min/max range and no dynamic mode.
func assertKimiLevelOnlyThinking(t *testing.T, model *ModelInfo, wantLevels []string) {
	t.Helper()
	if model.Thinking == nil {
		t.Fatalf("%s thinking support is nil", model.ID)
	}
	if !model.Thinking.ZeroAllowed {
		t.Fatalf("%s zero_allowed = false, want true", model.ID)
	}
	if model.Thinking.DynamicAllowed {
		t.Fatalf("%s dynamic_allowed = true, want false/absent", model.ID)
	}
	if model.Thinking.Min != 0 || model.Thinking.Max != 0 {
		t.Fatalf("%s thinking min/max = %d/%d, want 0/0 for level-only Kimi model", model.ID, model.Thinking.Min, model.Thinking.Max)
	}
	if !slices.Equal(model.Thinking.Levels, wantLevels) {
		t.Fatalf("%s levels = %v, want %v", model.ID, model.Thinking.Levels, wantLevels)
	}
}

func TestGetKimiModelsThinkingIsLevelOnly(t *testing.T) {
	models := GetKimiModels()
	for _, id := range []string{"kimi-k2-thinking", "kimi-k2.5", "kimi-k2.6", "kimi-k2.7-code", "kimi-k2.7-code-highspeed"} {
		model := findModelInfo(models, id)
		if model == nil {
			t.Fatalf("expected model %q", id)
		}
		if model.Thinking == nil {
			t.Fatalf("%s thinking is nil", id)
		}
		if model.Thinking.Min != 0 || model.Thinking.Max != 0 || model.Thinking.DynamicAllowed {
			t.Fatalf("%s thinking = %#v, want level-only without min/max/dynamic_allowed", id, model.Thinking)
		}
		if !slices.Equal(model.Thinking.Levels, []string{"low", "high"}) {
			t.Fatalf("%s levels = %v, want [low high]", id, model.Thinking.Levels)
		}
	}
}

func TestGitHubCopilotAutoModelUsesThreadEndpoint(t *testing.T) {
	t.Parallel()

	model := GetGitHubCopilotAutoModel()
	if model == nil {
		t.Fatal("GetGitHubCopilotAutoModel() returned nil")
	}
	if model.ID != "gh-auto" {
		t.Fatalf("model ID = %q, want gh-auto", model.ID)
	}
	if len(model.SupportedEndpoints) != 1 || model.SupportedEndpoints[0] != "/github/chat/threads/{thread_id}/messages" {
		t.Fatalf("supported endpoints = %v", model.SupportedEndpoints)
	}
}

func TestGitHubCopilotStaticModelsExcludeAuto(t *testing.T) {
	t.Parallel()

	models := GetGitHubCopilotModels()
	for _, modelID := range []string{"auto", "gh-auto"} {
		if findModelInfo(models, modelID) != nil {
			t.Errorf("GitHub Copilot static models unexpectedly contain %s", modelID)
		}
	}
}

func TestGitHubCopilotClaudeModelsSupportMessages(t *testing.T) {
	models := GetGitHubCopilotModels()
	required := map[string]bool{
		"claude-haiku-4.5":  false,
		"claude-opus-4.6":   false,
		"claude-opus-4.7":   false,
		"claude-opus-4.8":   false,
		"claude-sonnet-4.5": false,
		"claude-sonnet-4.6": false,
	}

	for _, model := range models {
		if _, ok := required[model.ID]; !ok {
			continue
		}
		required[model.ID] = true
		if !containsString(model.SupportedEndpoints, "/chat/completions") {
			t.Fatalf("model %q supported endpoints = %v, missing /chat/completions", model.ID, model.SupportedEndpoints)
		}
		if !containsString(model.SupportedEndpoints, "/messages") {
			t.Fatalf("model %q supported endpoints = %v, missing /messages", model.ID, model.SupportedEndpoints)
		}
	}

	for modelID, found := range required {
		if !found {
			t.Fatalf("expected GitHub Copilot model %q in definitions", modelID)
		}
	}
}

func containsString(items []string, want string) bool {
	return slices.Contains(items, want)
}

func TestCodexFreeModelsExcludeGPT55(t *testing.T) {
	model := findModelInfo(GetCodexFreeModels(), "gpt-5.5")
	if model != nil {
		t.Fatal("expected codex free tier to NOT include gpt-5.5")
	}
}

func TestCodexStaticModelsIncludeGPT55(t *testing.T) {
	tierModels := map[string][]*ModelInfo{
		"team": GetCodexTeamModels(),
		"plus": GetCodexPlusModels(),
		"pro":  GetCodexProModels(),
	}

	for tier, models := range tierModels {
		t.Run(tier, func(t *testing.T) {
			model := findModelInfo(models, "gpt-5.5")
			if model == nil {
				t.Fatalf("expected codex %s tier to include gpt-5.5", tier)
			}
			assertGPT55ModelInfo(t, tier, model)
		})
	}

	model := LookupStaticModelInfo("gpt-5.5")
	if model == nil {
		t.Fatal("expected LookupStaticModelInfo to find gpt-5.5")
	}
	assertGPT55ModelInfo(t, "lookup", model)
}

func TestModelOverrideHeadersFromEmbeddedModels(t *testing.T) {
	const wantUA = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"
	got := ModelOverrideHeaders("gpt-5.6-luna")
	if got == nil {
		t.Fatal("ModelOverrideHeaders(gpt-5.6-luna) = nil, want headers")
	}
	if got["user-agent"] != wantUA {
		t.Fatalf("user-agent = %q, want %q", got["user-agent"], wantUA)
	}
	if got["originator"] != "codex-tui" {
		t.Fatalf("originator = %q, want codex-tui", got["originator"])
	}
	if got := ModelOverrideHeaders("gpt-5.4"); got != nil {
		t.Fatalf("ModelOverrideHeaders(gpt-5.4) = %#v, want nil", got)
	}
}

func TestWithXAIBuiltinsAddsVideoModel(t *testing.T) {
	models := WithXAIBuiltins(nil)
	found := false
	for _, model := range models {
		if model != nil && model.ID == xaiBuiltinVideoModelID {
			found = true
			if model.OwnedBy != "xai" {
				t.Fatalf("OwnedBy = %q, want xai", model.OwnedBy)
			}
		}
	}
	if !found {
		t.Fatalf("expected %s builtin model", xaiBuiltinVideoModelID)
	}
}

func TestWithXAIBuiltinsIncludesImage20(t *testing.T) {
	models := WithXAIBuiltins(nil)
	for _, model := range models {
		if model != nil && model.ID == xaiBuiltinImage20ModelID {
			if model.Created != 1786060800 {
				t.Fatalf("created = %d, want 1786060800 (2026-08-07)", model.Created)
			}
			return
		}
	}
	t.Fatalf("expected xAI builtin model %s", xaiBuiltinImage20ModelID)
}

func TestWithXAIBuiltinsIncludesSpeechModels(t *testing.T) {
	models := WithXAIBuiltins(nil)
	found := map[string]*ModelInfo{}
	for _, model := range models {
		if model == nil {
			continue
		}
		if model.ID == xaiBuiltinSpeechModelID || model.ID == xaiBuiltinSpeechVoiceModelID {
			found[model.ID] = model
		}
	}
	for _, id := range []string{xaiBuiltinSpeechModelID, xaiBuiltinSpeechVoiceModelID} {
		model := found[id]
		if model == nil {
			t.Fatalf("expected xAI builtin model %s", id)
		}
		if model.OwnedBy != "xai" || model.Type != "xai" {
			t.Fatalf("%s owned_by/type = %s/%s, want xai/xai", id, model.OwnedBy, model.Type)
		}
	}
}

func TestGitHubCopilotStaticModelsContainExpectedIDs(t *testing.T) {
	t.Parallel()

	models := GetGitHubCopilotModels()
	wantIDs := []string{
		"gpt-5-mini", "claude-haiku-4.5",
		"gpt-5.4-mini", "claude-sonnet-4.5", "claude-sonnet-4.6",
		"gpt-5.2", "gpt-5.4", "gpt-5.3-codex",
		"gpt-5.5", "claude-opus-4.7", "claude-opus-4.8",
		"claude-opus-4.6",
	}
	for _, id := range wantIDs {
		if findModelInfo(models, id) == nil {
			t.Fatalf("static models missing required model %q", id)
		}
	}
}

func TestValidateModelsCatalogAllowsMissingSections(t *testing.T) {
	data := validTestModelsCatalog()
	data.XAI = nil

	if err := validateModelsCatalog(data); err != nil {
		t.Fatalf("validateModelsCatalog() error = %v", err)
	}
}

func TestValidateModelsCatalogRejectsInvalidDefinitions(t *testing.T) {
	data := validTestModelsCatalog()
	data.Claude = []*ModelInfo{{ID: ""}}

	if err := validateModelsCatalog(data); err == nil {
		t.Fatal("expected invalid model definition error")
	}
}

func validTestModelsCatalog() *staticModelsJSON {
	models := []*ModelInfo{{ID: "test-model"}}
	return &staticModelsJSON{
		Claude:      models,
		Gemini:      models,
		Vertex:      models,
		GeminiCLI:   models,
		AIStudio:    models,
		CodexFree:   models,
		CodexTeam:   models,
		CodexPlus:   models,
		CodexPro:    models,
		Kimi:        models,
		Antigravity: models,
		XAI:         models,
	}
}

func findModelInfo(models []*ModelInfo, id string) *ModelInfo {
	for _, model := range models {
		if model != nil && model.ID == id {
			return model
		}
	}
	return nil
}

func assertGPT55ModelInfo(t *testing.T, source string, model *ModelInfo) {
	t.Helper()

	if model.ID != "gpt-5.5" {
		t.Fatalf("%s id mismatch: got %q", source, model.ID)
	}
	if model.Object != "model" {
		t.Fatalf("%s object mismatch: got %q", source, model.Object)
	}
	if model.Created != 1776902400 {
		t.Fatalf("%s created timestamp mismatch: got %d", source, model.Created)
	}
	if model.OwnedBy != "openai" {
		t.Fatalf("%s owned_by mismatch: got %q", source, model.OwnedBy)
	}
	if model.Type != "openai" {
		t.Fatalf("%s type mismatch: got %q", source, model.Type)
	}
	if model.DisplayName != "GPT 5.5" {
		t.Fatalf("%s display name mismatch: got %q", source, model.DisplayName)
	}
	if model.Version != "gpt-5.5" {
		t.Fatalf("%s version mismatch: got %q", source, model.Version)
	}
	if model.Description != "Frontier model for complex coding, research, and real-world work." {
		t.Fatalf("%s description mismatch: got %q", source, model.Description)
	}
	if model.ContextLength != 272000 {
		t.Fatalf("%s context length mismatch: got %d", source, model.ContextLength)
	}
	if model.MaxCompletionTokens != 128000 {
		t.Fatalf("%s max completion tokens mismatch: got %d", source, model.MaxCompletionTokens)
	}
	if len(model.SupportedParameters) != 1 || model.SupportedParameters[0] != "tools" {
		t.Fatalf("%s supported parameters mismatch: got %v", source, model.SupportedParameters)
	}
	if model.Thinking == nil {
		t.Fatalf("%s missing thinking support", source)
	}

	want := []string{"low", "medium", "high", "xhigh"}
	if len(model.Thinking.Levels) != len(want) {
		t.Fatalf("%s thinking level count mismatch: got %d, want %d", source, len(model.Thinking.Levels), len(want))
	}
	for i, level := range want {
		if model.Thinking.Levels[i] != level {
			t.Fatalf("%s thinking level %d mismatch: got %q, want %q", source, i, model.Thinking.Levels[i], level)
		}
	}
}

func TestWithCodexBuiltinsIncludesImage25Models(t *testing.T) {
	models := WithCodexBuiltins(nil)
	expectedModels := map[string]string{
		"gpt-image-2.5-flare":    "GPT Image 2.5 Flare",
		"gpt-image-2.5-sunburst": "GPT Image 2.5 Sunburst",
		"gpt-image-2.5":          "GPT Image 2.5",
	}

	found := make(map[string]*ModelInfo)
	for _, model := range models {
		if model != nil {
			if _, ok := expectedModels[model.ID]; ok {
				found[model.ID] = model
			}
		}
	}

	for id, wantDisplayName := range expectedModels {
		model, ok := found[id]
		if !ok {
			t.Fatalf("expected builtin model %s in WithCodexBuiltins", id)
		}
		if model.DisplayName != wantDisplayName {
			t.Errorf("model %s DisplayName = %q, want %q", id, model.DisplayName, wantDisplayName)
		}
		if model.Object != "model" {
			t.Errorf("model %s Object = %q, want model", id, model.Object)
		}
		if model.OwnedBy != "openai" {
			t.Errorf("model %s OwnedBy = %q, want openai", id, model.OwnedBy)
		}
		if model.Type != "openai" {
			t.Errorf("model %s Type = %q, want openai", id, model.Type)
		}
		if model.Version != id {
			t.Errorf("model %s Version = %q, want %q", id, model.Version, id)
		}
		if model.Created != 1704067200 {
			t.Errorf("model %s Created = %d, want 1704067200", id, model.Created)
		}
	}
}

func TestAntigravityWebSearchModelFor_GroupInheritanceAndNativeCapabilities(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	const clientID = "test-antigravity-websearch-client"

	reg := GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(clientID)
	})

	reg.RegisterClient(clientID, "antigravity", []*ModelInfo{
		{
			ID:                 "gemini-3-native-only",
			SupportsWebSearch:  false,
			NativeCapabilities: &NativeCapabilities{WebSearch: boolPtr(true)},
		},
		{
			ID:                 "gemini-3-vetoed",
			SupportsWebSearch:  true,
			NativeCapabilities: &NativeCapabilities{WebSearch: boolPtr(false)},
		},
		{
			ID:                "gemini-3-pro-low",
			SupportsWebSearch: true,
		},
		{
			ID:                "gemini-3-pro-high",
			SupportsWebSearch: false,
		},
		{
			ID:                 "gemini-3-pro-medium",
			SupportsWebSearch:  false,
			NativeCapabilities: &NativeCapabilities{WebSearch: boolPtr(false)},
		},
		{
			ID:                "gemini-3-pro-image",
			SupportsWebSearch: true,
		},
		{
			ID:                "gemini-3-flash-high",
			SupportsWebSearch: false,
		},
		{
			ID:                "gemini-3-flash-lite-high",
			SupportsWebSearch: true,
		},
		{
			ID:                "gemini-3-base",
			SupportsWebSearch: true,
		},
		{
			ID:                "gemini-3-base-thinking",
			SupportsWebSearch: false,
		},
		{
			ID:                "gemini-3-image-only-high",
			SupportsWebSearch: false,
		},
		{
			ID:                "gemini-3-image-only-image",
			SupportsWebSearch: true,
		},
		{
			ID:                 "gemini-3-vetoed-sibling-low",
			SupportsWebSearch:  true,
			NativeCapabilities: &NativeCapabilities{WebSearch: boolPtr(false)},
		},
		{
			ID:                "gemini-3-vetoed-sibling-high",
			SupportsWebSearch: false,
		},
	})

	tests := []struct {
		modelID string
		want    string
	}{
		// Explicit native_capabilities.web_search=true works directly without siblings.
		{modelID: "gemini-3-native-only", want: "gemini-3-native-only"},
		// Explicit native_capabilities.web_search=false vetoes SupportsWebSearch=true.
		{modelID: "gemini-3-vetoed", want: ""},
		// Sibling in the same thinking group grants web search.
		{modelID: "gemini-3-pro-high", want: "gemini-3-pro-high"},
		// Explicit false vetoes sibling inheritance.
		{modelID: "gemini-3-pro-medium", want: ""},
		// Base model (id == group) grants web search to thinking-group variant.
		{modelID: "gemini-3-base-thinking", want: "gemini-3-base-thinking"},
		// Unrelated sub-model family sharing prefix must NOT grant web search.
		{modelID: "gemini-3-flash-high", want: ""},
		{modelID: "gemini-3-image-only-high", want: ""},
		// Sibling vetoed by native_capabilities.web_search=false must NOT grant web search.
		{modelID: "gemini-3-vetoed-sibling-high", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.modelID, func(t *testing.T) {
			if got := AntigravityWebSearchModelFor(tc.modelID); got != tc.want {
				t.Fatalf("AntigravityWebSearchModelFor(%q) = %q, want %q", tc.modelID, got, tc.want)
			}
		})
	}
}
