package qwenwork

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/tidwall/gjson"
)

func TestApplierModes(t *testing.T) {
	applier := NewApplier()
	modelInfo := &registry.ModelInfo{
		ID:       "flash",
		Type:     "qwenwork",
		Thinking: &registry.ThinkingSupport{Levels: []string{"minimal", "low", "medium", "high", "xhigh", "max"}},
	}

	// ModeLevel sets reasoning_effort.
	out, err := applier.Apply([]byte(`{"model":"flash"}`), thinking.ThinkingConfig{Mode: thinking.ModeLevel, Level: thinking.LevelHigh}, modelInfo)
	if err != nil {
		t.Fatalf("ModeLevel: %v", err)
	}
	if got := gjson.GetBytes(out, "reasoning_effort").String(); got != "high" {
		t.Fatalf("ModeLevel reasoning_effort = %q, want high", got)
	}

	// ModeNone deletes reasoning_effort.
	out, err = applier.Apply([]byte(`{"model":"flash","reasoning_effort":"high"}`), thinking.ThinkingConfig{Mode: thinking.ModeNone}, modelInfo)
	if err != nil {
		t.Fatalf("ModeNone: %v", err)
	}
	if gjson.GetBytes(out, "reasoning_effort").Exists() {
		t.Fatalf("ModeNone should remove reasoning_effort, got %s", out)
	}

	// ModeAuto omits reasoning_effort rather than emitting unsupported "auto".
	out, err = applier.Apply([]byte(`{"model":"flash","reasoning_effort":"low"}`), thinking.ThinkingConfig{Mode: thinking.ModeAuto}, modelInfo)
	if err != nil {
		t.Fatalf("ModeAuto: %v", err)
	}
	if gjson.GetBytes(out, "reasoning_effort").Exists() {
		t.Fatalf("ModeAuto should omit reasoning_effort, got %s", out)
	}

	// ModeBudget converts numeric budget to a discrete level.
	out, err = applier.Apply([]byte(`{"model":"flash"}`), thinking.ThinkingConfig{Mode: thinking.ModeBudget, Budget: 8192}, modelInfo)
	if err != nil {
		t.Fatalf("ModeBudget: %v", err)
	}
	if got := gjson.GetBytes(out, "reasoning_effort").String(); got == "" || got == "auto" {
		t.Fatalf("ModeBudget reasoning_effort = %q, want discrete level", got)
	}

	// Non-reasoning catalog model leaves body untouched.
	noThinkModel := &registry.ModelInfo{ID: "plain", Type: "qwenwork"}
	in := []byte(`{"model":"plain"}`)
	out, err = applier.Apply(in, thinking.ThinkingConfig{Mode: thinking.ModeLevel, Level: thinking.LevelHigh}, noThinkModel)
	if err != nil {
		t.Fatalf("non-reasoning model: %v", err)
	}
	if string(out) != string(in) {
		t.Fatalf("non-reasoning model mutated body: %s", out)
	}
}
