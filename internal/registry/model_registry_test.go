package registry

import (
	"reflect"
	"testing"
)

func TestConvertModelToMap_OpenAICapabilitiesGatedToQoder(t *testing.T) {
	r := newTestModelRegistry()

	nonQoder := &ModelInfo{
		ID:                       "gpt-5.4",
		Object:                   "model",
		OwnedBy:                  "openai",
		Type:                     "openai",
		SupportedInputModalities: []string{"TEXT", "IMAGE"},
		Thinking:                 &ThinkingSupport{Levels: []string{"low", "high"}},
	}
	nonQoderMap := r.convertModelToMap(nonQoder, "openai")
	for _, key := range []string{
		"supports_vision",
		"supports_images",
		"supports_tool_calls",
		"supports_reasoning",
		"input_modalities",
		"output_modalities",
		"capabilities",
	} {
		if _, exists := nonQoderMap[key]; exists {
			t.Fatalf("non-qoder model unexpectedly emitted %q = %#v", key, nonQoderMap[key])
		}
	}

	qoder := &ModelInfo{
		ID:                  "qmodel",
		Object:              "model",
		OwnedBy:             "qoder",
		Type:                "qoder",
		SupportsVision:      true,
		SupportsToolCalls:   true,
		ReasoningCanDisable: true,
		ReasoningEfforts:    []string{"low", "high"},
	}
	qoderMap := r.convertModelToMap(qoder, "openai")
	if got := qoderMap["supports_vision"]; got != true {
		t.Fatalf("supports_vision = %#v, want true", got)
	}
	if got := qoderMap["supports_images"]; got != true {
		t.Fatalf("supports_images = %#v, want true", got)
	}
	if got := qoderMap["supports_tool_calls"]; got != true {
		t.Fatalf("supports_tool_calls = %#v, want true", got)
	}
	if got := qoderMap["supports_reasoning"]; got != true {
		t.Fatalf("supports_reasoning = %#v, want true", got)
	}
	if got := qoderMap["input_modalities"]; !reflect.DeepEqual(got, []string{"text", "image"}) {
		t.Fatalf("input_modalities = %#v, want [text image]", got)
	}
	if got := qoderMap["output_modalities"]; !reflect.DeepEqual(got, []string{"text"}) {
		t.Fatalf("output_modalities = %#v, want [text]", got)
	}
	caps, ok := qoderMap["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities = %#v, want map[string]any", qoderMap["capabilities"])
	}
	if caps["vision"] != true || caps["tool_calls"] != true || caps["reasoning"] != true {
		t.Fatalf("capabilities = %#v, want all true", caps)
	}
}

func TestConvertModelToMap_ContextWindowsAndOffPeakEdgeCases(t *testing.T) {
	r := newTestModelRegistry()

	// ContextWindows set without labels or default must not emit null labels or empty default.
	// Partial off-peak window without OffPeakWindowEnd must not emit malformed "22:00-".
	partial := &ModelInfo{
		ID:                 "m-partial",
		OwnedBy:            "qoder",
		Type:               "qoder",
		ContextWindows:     []int{128000, 256000},
		OffPeakWindowStart: "22:00",
	}
	partialMap := r.convertModelToMap(partial, "openai")
	if got := partialMap["context_windows"]; !reflect.DeepEqual(got, []int{128000, 256000}) {
		t.Fatalf("context_windows = %#v, want [128000 256000]", got)
	}
	if _, exists := partialMap["context_window_labels"]; exists {
		t.Fatalf("context_window_labels should be omitted when empty, got %#v", partialMap["context_window_labels"])
	}
	if _, exists := partialMap["context_window_default"]; exists {
		t.Fatalf("context_window_default should be omitted when empty, got %#v", partialMap["context_window_default"])
	}
	if _, exists := partialMap["off_peak_window"]; exists {
		t.Fatalf("off_peak_window should be omitted when OffPeakWindowEnd is empty, got %#v", partialMap["off_peak_window"])
	}

	// Complete off-peak window with timezone and description.
	full := &ModelInfo{
		ID:                   "m-full",
		OwnedBy:              "qoder",
		Type:                 "qoder",
		ContextWindows:       []int{128000},
		ContextWindowLabels:  []string{"128k"},
		ContextWindowDefault: "128k",
		OffPeakActive:        true,
		OffPeakWindowStart:   "22:00",
		OffPeakWindowEnd:     "08:00",
		OffPeakTimezone:      "Asia/Shanghai",
		OffPeakDescription:   "Night discount",
	}
	fullMap := r.convertModelToMap(full, "openai")
	if got := fullMap["context_window_labels"]; !reflect.DeepEqual(got, []string{"128k"}) {
		t.Fatalf("context_window_labels = %#v, want [128k]", got)
	}
	if got := fullMap["context_window_default"]; got != "128k" {
		t.Fatalf("context_window_default = %#v, want 128k", got)
	}
	if got := fullMap["off_peak_active_now"]; got != true {
		t.Fatalf("off_peak_active_now = %#v, want true", got)
	}
	if got := fullMap["off_peak_window"]; got != "22:00-08:00" {
		t.Fatalf("off_peak_window = %#v, want 22:00-08:00", got)
	}
	if got := fullMap["off_peak_timezone"]; got != "Asia/Shanghai" {
		t.Fatalf("off_peak_timezone = %#v, want Asia/Shanghai", got)
	}
	if got := fullMap["off_peak_description"]; got != "Night discount" {
		t.Fatalf("off_peak_description = %#v, want Night discount", got)
	}
}

func TestGetAvailableModels_ClonesContextWindowsAndSupportedEndpoints(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("client-1", "qoder", []*ModelInfo{{
		ID:                 "qmodel-clone",
		OwnedBy:            "qoder",
		Type:               "qoder",
		ContextWindows:     []int{128000, 256000},
		SupportedEndpoints: []string{"/chat/completions", "/responses"},
	}})

	first := r.GetAvailableModels("openai")
	if len(first) != 1 {
		t.Fatalf("expected 1 model, got %d", len(first))
	}
	cw, ok := first[0]["context_windows"].([]int)
	if !ok || len(cw) != 2 {
		t.Fatalf("context_windows = %#v, want []int of len 2", first[0]["context_windows"])
	}
	cw[0] = 999
	ep, ok := first[0]["supported_endpoints"].([]string)
	if !ok || len(ep) != 2 {
		t.Fatalf("supported_endpoints = %#v, want []string of len 2", first[0]["supported_endpoints"])
	}
	ep[0] = "/mutated"

	second := r.GetAvailableModels("openai")
	if got := second[0]["context_windows"]; !reflect.DeepEqual(got, []int{128000, 256000}) {
		t.Fatalf("cached context_windows mutated: got %#v", got)
	}
	if got := second[0]["supported_endpoints"]; !reflect.DeepEqual(got, []string{"/chat/completions", "/responses"}) {
		t.Fatalf("cached supported_endpoints mutated: got %#v", got)
	}
}

func TestCloneModelInfo_DeepClonesNewFields(t *testing.T) {
	enabled := true
	peak := 2.0
	valley := 0.5
	webSearch := true
	orig := &ModelInfo{
		ID:                  "m1",
		SupportedEndpoints:  []string{"/chat/completions"},
		ContextWindows:      []int{128000},
		ContextWindowLabels: []string{"128k"},
		ReasoningEfforts:    []string{"low", "high"},
		QoderEnabled:        &enabled,
		PriceFactorPeak:     &peak,
		PriceFactorValley:   &valley,
		NativeCapabilities:  &NativeCapabilities{WebSearch: &webSearch},
		Thinking:            &ThinkingSupport{Levels: []string{"low"}, Modes: []string{"persistent"}},
	}

	cloned := cloneModelInfo(orig)
	cloned.SupportedEndpoints[0] = "/mutated"
	cloned.ContextWindows[0] = 1
	cloned.ContextWindowLabels[0] = "1k"
	cloned.ReasoningEfforts[0] = "max"
	*cloned.QoderEnabled = false
	*cloned.PriceFactorPeak = 9.0
	*cloned.PriceFactorValley = 9.0
	*cloned.NativeCapabilities.WebSearch = false
	cloned.Thinking.Modes[0] = "other"

	if orig.SupportedEndpoints[0] != "/chat/completions" {
		t.Fatalf("orig.SupportedEndpoints mutated: %v", orig.SupportedEndpoints)
	}
	if orig.ContextWindows[0] != 128000 {
		t.Fatalf("orig.ContextWindows mutated: %v", orig.ContextWindows)
	}
	if orig.ContextWindowLabels[0] != "128k" {
		t.Fatalf("orig.ContextWindowLabels mutated: %v", orig.ContextWindowLabels)
	}
	if orig.ReasoningEfforts[0] != "low" {
		t.Fatalf("orig.ReasoningEfforts mutated: %v", orig.ReasoningEfforts)
	}
	if !*orig.QoderEnabled || *orig.PriceFactorPeak != 2.0 || *orig.PriceFactorValley != 0.5 {
		t.Fatalf("orig pointer fields mutated")
	}
	if !*orig.NativeCapabilities.WebSearch {
		t.Fatalf("orig.NativeCapabilities.WebSearch mutated")
	}
	if orig.Thinking.Modes[0] != "persistent" {
		t.Fatalf("orig.Thinking.Modes mutated: %v", orig.Thinking.Modes)
	}
}
