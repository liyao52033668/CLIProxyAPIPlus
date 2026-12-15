package helps

import (
	"encoding/json"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

// KiroUsageState distinguishes upstream zeroes from absent fields. InputTokens
// is the uncached portion once cache counts are reported; a local estimate or
// a legacy prompt total must never be added to the cache counts a second time.
type KiroUsageState struct {
	ContextPercentage                         float64
	HasInput, HasOutput                       bool
	preciseInput, preciseOutput, preciseTotal bool
	fullInput                                 int64
	hasFullInput, hasUncached                 bool
}

// Observe merges an event and its known usage envelopes in source order.
func (s *KiroUsageState) Observe(detail *usage.Detail, event map[string]any) bool {
	updated := s.merge(detail, event)
	for _, key := range []string{"supplementaryWebLinksEvent", "metricsEvent", "contextUsageEvent", "messageMetadataEvent", "metadataEvent"} {
		if nested, ok := event[key].(map[string]any); ok && s.merge(detail, nested) {
			updated = true
		}
	}
	return updated
}

func (s *KiroUsageState) merge(d *usage.Detail, event map[string]any) bool {
	changed := false
	if pct, ok := kiroTokenUsageFloat64(event, "contextUsagePercentage"); ok {
		s.ContextPercentage = pct
	}
	legacy, _ := event["usage"].(map[string]any)
	if !s.preciseInput {
		input, found := kiroTokenUsageInt64(event, "inputTokens")
		if !found {
			input, found = kiroTokenUsageInt64(legacy, "input_tokens")
		}
		if !found {
			input, found = kiroTokenUsageInt64(legacy, "prompt_tokens")
		}
		if found {
			s.fullInput, d.InputTokens, s.hasFullInput, s.HasInput, changed = input, input, true, true, true
		}
	}
	if !s.preciseOutput {
		output, found := kiroTokenUsageInt64(event, "outputTokens")
		if !found {
			output, found = kiroTokenUsageInt64(legacy, "output_tokens")
		}
		if !found {
			output, found = kiroTokenUsageInt64(legacy, "completion_tokens")
		}
		if found {
			d.OutputTokens, s.HasOutput, changed = output, true, true
		}
	}
	if !s.preciseTotal {
		total, found := kiroTokenUsageInt64(event, "totalTokens")
		if !found {
			total, found = kiroTokenUsageInt64(legacy, "total_tokens")
		}
		if found {
			d.TotalTokens, changed = total, true
		}
	}
	tokens, ok := event["tokenUsage"].(map[string]any)
	if !ok {
		return changed
	}
	if pct, ok := kiroTokenUsageFloat64(tokens, "contextUsagePercentage"); ok {
		s.ContextPercentage = pct
	}
	if _, ok := kiroTokenUsageInt64(tokens, "uncachedInputTokens"); ok {
		s.hasUncached = true
	}
	if _, ok := kiroTokenUsageInt64(tokens, "outputTokens"); ok {
		s.preciseOutput, s.HasOutput = true, true
	}
	if _, ok := kiroTokenUsageInt64(tokens, "totalTokens"); ok {
		s.preciseTotal = true
	}
	updated, precise := ApplyKiroTokenUsage(d, tokens)
	if precise {
		s.preciseInput, s.HasInput = true, true
		if !s.hasUncached {
			d.InputTokens = 0
			if s.hasFullInput {
				d.InputTokens = max(0, s.fullInput-d.CacheReadTokens-d.CacheCreationTokens)
			}
		}
	}
	return changed || updated
}

// ApplyKiroTokenUsage copies the nested tokenUsage breakdown reported by the
// Kiro API into detail. Cache-read and cache-write tokens are kept in their
// own fields instead of being folded into InputTokens, so downstream usage
// accounting and Claude/OpenAI usage payloads stay accurate.
// It returns (updated, hasPreciseInput), where hasPreciseInput is true only
// when upstream reported at least one input or cache token count.
func ApplyKiroTokenUsage(detail *usage.Detail, tokenUsage map[string]interface{}) (bool, bool) {
	if detail == nil || tokenUsage == nil {
		return false, false
	}
	updated := false
	hasPreciseInput := false
	if outputTokens, ok := kiroTokenUsageInt64(tokenUsage, "outputTokens"); ok {
		detail.OutputTokens = outputTokens
		updated = true
	}
	if totalTokens, ok := kiroTokenUsageInt64(tokenUsage, "totalTokens"); ok {
		detail.TotalTokens = totalTokens
		updated = true
	}
	if uncachedInputTokens, ok := kiroTokenUsageInt64(tokenUsage, "uncachedInputTokens"); ok {
		detail.InputTokens = uncachedInputTokens
		updated = true
		hasPreciseInput = true
	}
	if cacheReadTokens, ok := kiroTokenUsageInt64(tokenUsage, "cacheReadInputTokens"); ok {
		detail.CacheReadTokens = cacheReadTokens
		detail.CachedTokens = cacheReadTokens
		updated = true
		hasPreciseInput = true
	}
	if cacheCreationTokens, ok := kiroTokenUsageInt64(tokenUsage, "cacheWriteInputTokens"); ok {
		detail.CacheCreationTokens = cacheCreationTokens
		updated = true
		hasPreciseInput = true
	}
	return updated, hasPreciseInput
}

func kiroTokenUsageInt64(tokenUsage map[string]interface{}, key string) (int64, bool) {
	raw, ok := tokenUsage[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch value := raw.(type) {
	case int:
		return int64(value), true
	case int8:
		return int64(value), true
	case int16:
		return int64(value), true
	case int32:
		return int64(value), true
	case int64:
		return value, true
	case uint:
		return int64(value), true
	case uint8:
		return int64(value), true
	case uint16:
		return int64(value), true
	case uint32:
		return int64(value), true
	case uint64:
		return int64(value), true
	case float32:
		return int64(value), true
	case float64:
		return int64(value), true
	case json.Number:
		if n, err := value.Int64(); err == nil {
			return n, true
		}
		if n, err := value.Float64(); err == nil {
			return int64(n), true
		}
	}
	return 0, false
}

func kiroTokenUsageFloat64(tokenUsage map[string]interface{}, key string) (float64, bool) {
	raw, ok := tokenUsage[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch value := raw.(type) {
	case int:
		return float64(value), true
	case int8:
		return float64(value), true
	case int16:
		return float64(value), true
	case int32:
		return float64(value), true
	case int64:
		return float64(value), true
	case uint:
		return float64(value), true
	case uint8:
		return float64(value), true
	case uint16:
		return float64(value), true
	case uint32:
		return float64(value), true
	case uint64:
		return float64(value), true
	case float32:
		return float64(value), true
	case float64:
		return value, true
	case json.Number:
		n, err := value.Float64()
		return n, err == nil
	}
	return 0, false
}
