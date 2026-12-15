// Package qwenwork implements thinking configuration for QwenWork models.
//
// QwenWork serves OpenAI-compatible chat completions and controls reasoning
// through the discrete reasoning_effort levels.
package qwenwork

import (
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Applier implements thinking.ProviderApplier for QwenWork models.
type Applier struct{}

var _ thinking.ProviderApplier = (*Applier)(nil)

// NewApplier creates a new QwenWork thinking applier.
func NewApplier() *Applier { return &Applier{} }

func init() {
	thinking.RegisterProvider("qwenwork", NewApplier())
}

// Apply writes a discrete reasoning_effort level, or removes the field when
// thinking is disabled. Token budgets are translated to the nearest level.
func (a *Applier) Apply(body []byte, config thinking.ThinkingConfig, modelInfo *registry.ModelInfo) ([]byte, error) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		body = []byte(`{}`)
	}
	if modelInfo != nil && !thinking.IsUserDefinedModel(modelInfo) && modelInfo.Thinking == nil {
		return body, nil
	}

	switch config.Mode {
	case thinking.ModeNone:
		result, _ := sjson.DeleteBytes(body, "reasoning_effort")
		return result, nil
	case thinking.ModeLevel:
		if config.Level == "" {
			return body, nil
		}
		result, _ := sjson.SetBytes(body, "reasoning_effort", string(config.Level))
		return result, nil
	case thinking.ModeAuto:
		// QwenWork only accepts explicit discrete levels (minimal..max); omit
		// reasoning_effort so the upstream selects its default automatic mode.
		result, _ := sjson.DeleteBytes(body, "reasoning_effort")
		return result, nil
	case thinking.ModeBudget:
		level, ok := thinking.ConvertBudgetToLevel(config.Budget)
		if !ok {
			return body, nil
		}
		result, _ := sjson.SetBytes(body, "reasoning_effort", level)
		return result, nil
	default:
		return body, nil
	}
}
