package helps

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
)

// QoderBlankResponseMeta returns an empty response_meta object matching the
// Qoder upstream envelope shape.
func QoderBlankResponseMeta() map[string]any {
	return map[string]any{
		"id": "",
		"usage": map[string]any{
			"prompt_tokens":     0,
			"completion_tokens": 0,
			"total_tokens":      0,
			"completion_tokens_details": map[string]any{
				"reasoning_tokens": 0,
			},
			"prompt_tokens_details": map[string]any{
				"cached_tokens": 0,
			},
		},
	}
}

// QoderNormalizeMessageText extracts plain text from a message's content or
// contents fields.
func QoderNormalizeMessageText(message map[string]any) string {
	text := QoderNormalizeContent(message["content"])
	if strings.TrimSpace(text) != "" {
		return text
	}
	return QoderNormalizeContent(message["contents"])
}

// QoderNormalizeContent flattens a message content carrier to plain text.
func QoderNormalizeContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		return qoderNormalizeContentParts(v)
	case []map[string]any:
		return qoderNormalizeContentParts(v)
	case map[string]any:
		return qoderNormalizeContentPart(v)
	default:
		return ""
	}
}

func qoderNormalizeContentParts[T any](items []T) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		part := strings.TrimSpace(qoderNormalizeContentPart(item))
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n\n")
}

func qoderNormalizeContentPart(item any) string {
	switch v := item.(type) {
	case string:
		return v
	case map[string]any:
		if text, ok := v["text"].(string); ok {
			return text
		}
		if typeName, _ := v["type"].(string); typeName == "image_url" || typeName == "input_image" || typeName == "image" {
			if rawURL := QoderImageURL(v); strings.TrimSpace(rawURL) != "" {
				return "[image] " + rawURL
			}
		}
		if nested, ok := v["content"]; ok {
			return QoderNormalizeContent(nested)
		}
	}
	return ""
}

// QoderSanitizeMessages strips third-party client fingerprint strings from all
// message text carriers without cloning untouched messages.
func QoderSanitizeMessages(messages []any) []any {
	if len(messages) == 0 {
		return messages
	}
	var out []any
	changed := false
	for i, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			if changed {
				out = append(out, raw)
			}
			continue
		}
		var newContent any
		contentChanged := false
		if content, exists := m["content"]; exists {
			newContent, contentChanged = QoderSanitizeContentValue(content)
		}
		var newRC string
		rcChanged := false
		if rc, okRC := m["reasoning_content"].(string); okRC {
			if sanitized := QoderSanitizeText(rc); sanitized != rc {
				newRC = sanitized
				rcChanged = true
			}
		}
		var newCalls []any
		callsChanged := false
		if calls, okCalls := m["tool_calls"].([]any); okCalls {
			newCalls, callsChanged = QoderSanitizeToolCalls(calls)
		}
		if !contentChanged && !rcChanged && !callsChanged {
			if changed {
				out = append(out, raw)
			}
			continue
		}
		if !changed {
			changed = true
			out = make([]any, 0, len(messages))
			out = append(out, messages[:i]...)
		}
		clone := make(map[string]any, len(m))
		for key, value := range m {
			clone[key] = value
		}
		if contentChanged {
			clone["content"] = newContent
		}
		if rcChanged {
			clone["reasoning_content"] = newRC
		}
		if callsChanged {
			clone["tool_calls"] = newCalls
		}
		out = append(out, clone)
	}
	if !changed {
		return messages
	}
	return out
}

// QoderSanitizeContentValue reports whether a content value changed so message
// maps with slice content never get compared by value.
func QoderSanitizeContentValue(content any) (any, bool) {
	switch v := content.(type) {
	case string:
		sanitized := QoderSanitizeText(v)
		return sanitized, sanitized != v
	case []any:
		var out []any
		changed := false
		for i, part := range v {
			if m, ok := part.(map[string]any); ok {
				if typ, _ := m["type"].(string); typ == "text" {
					if text, okText := m["text"].(string); okText {
						sanitized := QoderSanitizeText(text)
						if sanitized != text {
							if !changed {
								changed = true
								out = make([]any, 0, len(v))
								out = append(out, v[:i]...)
							}
							clone := make(map[string]any, len(m))
							for k, val := range m {
								clone[k] = val
							}
							clone["text"] = sanitized
							out = append(out, clone)
							continue
						}
					}
				}
			}
			if changed {
				out = append(out, part)
			}
		}
		if !changed {
			return content, false
		}
		return out, true
	default:
		return content, false
	}
}

// QoderBackfillReasoningContent ensures every assistant message carries a
// reasoning_content field when the conversation already has reasoning traces.
func QoderBackfillReasoningContent(messages []any) []any {
	hasTrace := false
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, exists := m["reasoning_content"]; exists {
			hasTrace = true
			break
		}
		if _, exists := m["reasoning"]; exists {
			hasTrace = true
			break
		}
	}
	if !hasTrace {
		return messages
	}
	out := make([]any, 0, len(messages))
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			out = append(out, raw)
			continue
		}
		if role, _ := m["role"].(string); role == "assistant" {
			if _, exists := m["reasoning_content"]; !exists {
				clone := make(map[string]any, len(m)+1)
				for key, value := range m {
					clone[key] = value
				}
				if legacy, okLegacy := m["reasoning"].(string); okLegacy {
					clone["reasoning_content"] = legacy
				} else {
					clone["reasoning_content"] = ""
				}
				out = append(out, clone)
				continue
			}
		}
		out = append(out, raw)
	}
	return out
}

// QoderApplyKimiToolProtocol appends the stable Kimi tool protocol prompt.
func QoderApplyKimiToolProtocol(messages []any) []any {
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "system" {
			content, _ := m["content"].(string)
			if !strings.Contains(content, QoderKimiToolProtocolPrompt) {
				m["content"] = strings.TrimSpace(content + "\n\n" + QoderKimiToolProtocolPrompt)
			}
			return messages
		}
	}
	system := map[string]any{
		"role":                        "system",
		"content":                     QoderKimiToolProtocolPrompt,
		"response_meta":               QoderBlankResponseMeta(),
		"reasoning_content_signature": "",
	}
	return append([]any{system}, messages...)
}

// QoderMessageHasImageParts reports whether a message carries structured image
// parts (image_url, input_image, or image) rather than plain string text.
func QoderMessageHasImageParts(m map[string]any) bool {
	if m == nil {
		return false
	}
	return qoderStructuredContentHasImage(m["content"]) || qoderStructuredContentHasImage(m["contents"])
}

func qoderStructuredContentHasImage(content any) bool {
	switch v := content.(type) {
	case []any:
		for _, item := range v {
			if qoderStructuredPartIsImage(item) {
				return true
			}
		}
	case []map[string]any:
		for _, item := range v {
			if qoderStructuredPartIsImage(item) {
				return true
			}
		}
	case map[string]any:
		return qoderStructuredPartIsImage(v)
	}
	return false
}

func qoderStructuredPartIsImage(part any) bool {
	m, ok := part.(map[string]any)
	if !ok {
		return false
	}
	typeName, _ := m["type"].(string)
	switch typeName {
	case "image_url", "input_image", "image":
		return true
	case "text", "input_text", "output_text", "summary_text":
		return false
	}
	if QoderImageURL(m) != "" {
		return true
	}
	if nested, exists := m["content"]; exists {
		return qoderStructuredContentHasImage(nested)
	}
	return false
}

// QoderMessageContentParts keeps structured multimodal parts for user messages
// while flattening text-only content to a plain string.
func QoderMessageContentParts(m map[string]any, fallbackText string) any {
	content := m["content"]
	if content == nil {
		content = m["contents"]
	}
	var parts []any
	switch v := content.(type) {
	case []any:
		parts = QoderConvertContentParts(v)
	case []map[string]any:
		raw := make([]any, 0, len(v))
		for _, item := range v {
			raw = append(raw, item)
		}
		parts = QoderConvertContentParts(raw)
	case map[string]any:
		parts = QoderConvertContentParts([]any{v})
	}
	hasImage := false
	for _, part := range parts {
		if pm, ok := part.(map[string]any); ok {
			if typ, _ := pm["type"].(string); typ == "image_url" {
				hasImage = true
				break
			}
		}
	}
	if !hasImage {
		return fallbackText
	}
	return parts
}

// QoderConvertContentParts normalizes OpenAI/Anthropic multimodal parts into
// Qoder's content-part schema.
func QoderConvertContentParts(items []any) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		switch v := item.(type) {
		case string:
			out = append(out, map[string]any{"type": "text", "text": v})
		case map[string]any:
			typeName, _ := v["type"].(string)
			switch typeName {
			case "text", "input_text", "output_text", "summary_text":
				if text, ok := v["text"].(string); ok {
					out = append(out, map[string]any{"type": "text", "text": text})
				}
			case "image_url", "input_image", "image":
				imgURL := QoderImageURL(v)
				if imgURL != "" {
					out = append(out, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": imgURL},
					})
				}
			default:
				if imgURL := QoderImageURL(v); imgURL != "" {
					out = append(out, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": imgURL},
					})
				}
			}
		}
	}
	return out
}

// QoderImageURL extracts an image URL or base64 data URI from a structured part.
func QoderImageURL(part map[string]any) string {
	switch raw := part["image_url"].(type) {
	case string:
		return raw
	case map[string]any:
		if imgURL, ok := raw["url"].(string); ok {
			return imgURL
		}
	}
	if imgURL, ok := part["url"].(string); ok {
		return imgURL
	}
	if data, ok := part["data"].(string); ok && data != "" {
		mime, _ := part["mime_type"].(string)
		if mime == "" {
			mime, _ = part["mimeType"].(string)
		}
		if mime == "" {
			mime = "image/png"
		}
		return "data:" + mime + ";base64," + data
	}
	if source, ok := part["source"].(map[string]any); ok {
		if data, okData := source["data"].(string); okData && data != "" {
			mime, _ := source["media_type"].(string)
			if mime == "" {
				mime, _ = source["mime_type"].(string)
			}
			if mime == "" {
				mime = "image/png"
			}
			return "data:" + mime + ";base64," + data
		}
		if imgURL, okURL := source["url"].(string); okURL && imgURL != "" {
			return imgURL
		}
	}
	return ""
}

// QoderBuildUserMessageWithParts builds a user message carrying structured
// content parts (multimodal) instead of a flattened text-only contents entry.
func QoderBuildUserMessageWithParts(parts any) map[string]any {
	text := QoderNormalizeContent(parts)
	return map[string]any{
		"role":                        "user",
		"content":                     parts,
		"contents":                    []map[string]any{{"type": "text", "text": text}},
		"response_meta":               QoderBlankResponseMeta(),
		"reasoning_content_signature": "",
	}
}

// QoderRequestMaxTokens resolves the client's requested max token budget.
func QoderRequestMaxTokens(maxTokens, maxCompletionTokens int64) int {
	if maxTokens > 0 {
		return int(maxTokens)
	}
	if maxCompletionTokens > 0 {
		return int(maxCompletionTokens)
	}
	return 0
}

// QoderValidateReasoningEffort returns the effort value when it is one of the
// discrete levels Qoder understands, otherwise empty string.
func QoderValidateReasoningEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case "low", "medium", "high", "xhigh", "max", string(thinking.LevelNone):
		return normalized
	default:
		return ""
	}
}

// QoderNormalizeReasoningEffort normalizes a requested effort level to a level
// supported by the model catalog. Unsupported levels pick the nearest supported
// level, biasing toward the catalog default on ties.
func QoderNormalizeReasoningEffort(effort, supportedEfforts, defaultEffort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	if normalized == "" {
		return ""
	}
	switch normalized {
	case "none", "off", "disabled", "disable", "false", "0", "no":
		return string(thinking.LevelNone)
	}
	supported := qoderParseEfforts(supportedEfforts)
	if len(supported) == 0 {
		return QoderValidateReasoningEffort(normalized)
	}
	for _, level := range supported {
		if level == normalized {
			return level
		}
	}
	rank := qoderEffortRank(normalized)
	if rank < 0 {
		if defaultEffort != "" {
			return defaultEffort
		}
		return supported[0]
	}
	defaultRank := qoderEffortRank(defaultEffort)
	best := supported[0]
	bestScore := 1 << 30
	for _, level := range supported {
		candidateRank := qoderEffortRank(level)
		if candidateRank < 0 {
			continue
		}
		score := qoderAbsInt(candidateRank-rank)*10 + qoderAbsInt(candidateRank-defaultRank)
		if score < bestScore {
			best, bestScore = level, score
		}
	}
	return best
}

func qoderParseEfforts(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.ToLower(strings.TrimSpace(part))
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func qoderEffortRank(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none":
		return 0
	case "minimal":
		return 1
	case "low":
		return 2
	case "medium":
		return 3
	case "high":
		return 4
	case "xhigh":
		return 5
	case "max":
		return 6
	default:
		return -1
	}
}

func qoderAbsInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
