// Package registry provides model definitions and lookup helpers for various AI providers.
// Static model metadata is loaded from the embedded models.json file and can be refreshed from network.
package registry

import (
	"strings"
)

const (
	codexBuiltinImageModelID           = "gpt-image-2"
	codexBuiltinImage25FlareModelID    = "gpt-image-2.5-flare"
	codexBuiltinImage25SunburstModelID = "gpt-image-2.5-sunburst"
	codexBuiltinImage25ModelID         = "gpt-image-2.5"
	codexBuiltinImage26FlareModelID    = "gpt-image-2.6-flare"
	codexBuiltinImage26SunburstModelID = "gpt-image-2.6-sunburst"
	codexBuiltinImage26ModelID         = "gpt-image-2.6"
	xaiBuiltinImageModelID             = "grok-imagine-image"
	xaiBuiltinImageQualityModelID      = "grok-imagine-image-quality"
	xaiBuiltinImage20ModelID           = "grok-imagine-image-2.0"
	xaiBuiltinVideoModelID             = "grok-imagine-video"
	xaiBuiltinVideo15ModelID           = "grok-imagine-video-1.5"
	xaiBuiltinVideo15PreviewAlias      = "grok-imagine-video-1.5-preview"
	xaiBuiltinSpeechModelID            = "grok-tts"
	xaiBuiltinSpeechVoiceModelID       = "grok-voice-tts-1.0"
)

// staticModelsJSON mirrors the top-level structure of models.json.
type staticModelsJSON struct {
	Claude      []*ModelInfo `json:"claude"`
	Gemini      []*ModelInfo `json:"gemini"`
	Vertex      []*ModelInfo `json:"vertex"`
	GeminiCLI   []*ModelInfo `json:"gemini-cli"`
	AIStudio    []*ModelInfo `json:"aistudio"`
	CodexFree   []*ModelInfo `json:"codex-free"`
	CodexTeam   []*ModelInfo `json:"codex-team"`
	CodexPlus   []*ModelInfo `json:"codex-plus"`
	CodexPro    []*ModelInfo `json:"codex-pro"`
	Kimi        []*ModelInfo `json:"kimi"`
	Antigravity []*ModelInfo `json:"antigravity"`
	XAI         []*ModelInfo `json:"xai"`
	Devin       []*ModelInfo `json:"devin"`
	LobsterAI   []*ModelInfo `json:"lobsterai"`
	Meta        []*ModelInfo `json:"meta"`
}

// GetClaudeModels returns the standard Claude model definitions.
func GetClaudeModels() []*ModelInfo {
	return cloneModelInfos(getModels().Claude)
}

// GetGeminiModels returns the standard Gemini model definitions.
func GetGeminiModels() []*ModelInfo {
	return cloneModelInfos(getModels().Gemini)
}

// GetGeminiVertexModels returns Gemini model definitions for Vertex AI.
func GetGeminiVertexModels() []*ModelInfo {
	return cloneModelInfos(getModels().Vertex)
}

// GetGeminiCLIModels returns Gemini model definitions for the Gemini CLI.
func GetGeminiCLIModels() []*ModelInfo {
	return cloneModelInfos(getModels().GeminiCLI)
}

// GetAIStudioModels returns model definitions for AI Studio.
func GetAIStudioModels() []*ModelInfo {
	return cloneModelInfos(getModels().AIStudio)
}

// GetCodexFreeModels returns model definitions for the Codex free plan tier.
func GetCodexFreeModels() []*ModelInfo {
	models := cloneModelInfos(getModels().CodexFree)
	filtered := models[:0]
	for _, model := range models {
		if model != nil && strings.EqualFold(strings.TrimSpace(model.ID), "gpt-5.5") {
			continue
		}
		filtered = append(filtered, model)
	}
	return WithCodexBuiltins(filtered)
}

// GetCodexTeamModels returns model definitions for the Codex team plan tier.
func GetCodexTeamModels() []*ModelInfo {
	return WithCodexBuiltins(cloneModelInfos(getModels().CodexTeam))
}

// GetCodexPlusModels returns model definitions for the Codex plus plan tier.
func GetCodexPlusModels() []*ModelInfo {
	return WithCodexBuiltins(cloneModelInfos(getModels().CodexPlus))
}

// GetCodexProModels returns model definitions for the Codex pro plan tier.
func GetCodexProModels() []*ModelInfo {
	return WithCodexBuiltins(cloneModelInfos(getModels().CodexPro))
}

// GetKimiModels returns the standard Kimi (Moonshot AI) model definitions.
func GetKimiModels() []*ModelInfo {
	return cloneModelInfos(getModels().Kimi)
}

// GetAntigravityModels returns the standard Antigravity model definitions.
func GetAntigravityModels() []*ModelInfo {
	return cloneModelInfos(getModels().Antigravity)
}

var staticDevinModels = []*ModelInfo{
	devinBuiltinSWE16SlowModelInfo(),
	{
		ID:                  "devin/swe-2",
		Type:                "devin",
		OwnedBy:             "cognition",
		DisplayName:         "SWE-2",
		ContextLength:       262000,
		MaxCompletionTokens: 128000,
		Thinking: &ThinkingSupport{
			Levels: []string{"medium", "high", "max"},
		},
	},
	{
		ID:                  "devin/claude-fable-5-1",
		Type:                "devin",
		OwnedBy:             "anthropic",
		DisplayName:         "Claude Fable 5.1",
		ContextLength:       1000000,
		MaxCompletionTokens: 64000,
		Thinking: &ThinkingSupport{
			Levels: []string{"low", "medium", "high", "xhigh", "max"},
		},
	},
	{
		ID:                  "devin/gpt-6-astra",
		Type:                "devin",
		OwnedBy:             "openai",
		DisplayName:         "GPT-6 Astra",
		ContextLength:       1000000,
		MaxCompletionTokens: 64000,
		Thinking: &ThinkingSupport{
			Levels: []string{"low", "medium", "high", "xhigh", "max"},
		},
	},
	{
		ID:                  "devin/glm-5-2",
		Type:                "devin",
		OwnedBy:             "zhipu",
		DisplayName:         "GLM-5.2",
		ContextLength:       200000,
		MaxCompletionTokens: 64000,
		Thinking: &ThinkingSupport{
			Levels: []string{"none", "high"},
		},
	},
	{
		ID:                  "devin/glm-5-3",
		Type:                "devin",
		OwnedBy:             "zhipu",
		DisplayName:         "GLM-5.3",
		ContextLength:       1048576,
		MaxCompletionTokens: 128000,
		Thinking: &ThinkingSupport{
			Levels: []string{"low", "high", "max"},
		},
	},
	{
		ID:                  "devin/glm-5-3-flash",
		Type:                "devin",
		OwnedBy:             "zhipu",
		DisplayName:         "GLM-5.3 Flash",
		ContextLength:       1000000,
		MaxCompletionTokens: 128000,
		Thinking: &ThinkingSupport{
			Levels: []string{"low", "high", "max"},
		},
	},
	{
		ID:                  "devin/gpt-5-6-sol",
		Type:                "devin",
		OwnedBy:             "openai",
		DisplayName:         "GPT-5.6 Sol",
		ContextLength:       1000000,
		MaxCompletionTokens: 128000,
		Thinking: &ThinkingSupport{
			Levels: []string{"none", "low", "medium", "high", "xhigh", "max"},
		},
	},
	{
		ID:                  "devin/gemini-3-8-flash",
		Type:                "devin",
		OwnedBy:             "google",
		DisplayName:         "Gemini 3.8 Flash",
		ContextLength:       1048576,
		MaxCompletionTokens: 65536,
		Thinking: &ThinkingSupport{
			Levels: []string{"low", "medium", "high"},
		},
	},
	{
		ID:                  "devin/grok-4-6",
		Type:                "devin",
		OwnedBy:             "xai",
		DisplayName:         "Grok 4.6",
		ContextLength:       500000,
		MaxCompletionTokens: 131072,
		Thinking: &ThinkingSupport{
			Levels: []string{"low", "medium", "high", "xhigh"},
		},
	},
	{
		ID:                  "devin/deepseek-v4-flash",
		Type:                "devin",
		OwnedBy:             "deepseek",
		DisplayName:         "DeepSeek V4 Flash",
		ContextLength:       1048576,
		MaxCompletionTokens: 64000,
		Thinking: &ThinkingSupport{
			Levels: []string{"high", "max"},
		},
	},
	{
		ID:                  "devin/deepseek-v4-1-flash",
		Type:                "devin",
		OwnedBy:             "deepseek",
		DisplayName:         "DeepSeek V4.1 Flash",
		ContextLength:       1048576,
		MaxCompletionTokens: 64000,
		Thinking: &ThinkingSupport{
			Levels: []string{"high", "max"},
		},
	},
}

// AntigravityWebSearchModelFor returns the Antigravity model that should run a
// native web search request for modelID.
func AntigravityWebSearchModelFor(modelID string) string {
	modelID = normalizeAntigravityCapabilityModelID(modelID)
	if modelID == "" {
		return ""
	}
	models := GetGlobalRegistry().GetAvailableModelsByProvider("antigravity")
	for _, model := range models {
		if model == nil {
			continue
		}
		currentModelID := normalizeAntigravityCapabilityModelID(model.ID)
		if currentModelID == "" {
			continue
		}
		if currentModelID == modelID {
			if model.NativeCapabilities != nil && model.NativeCapabilities.WebSearch != nil {
				if *model.NativeCapabilities.WebSearch {
					return currentModelID
				}
				return ""
			}
			if model.SupportsWebSearch {
				return currentModelID
			}
			if _, ok := antigravityStaticWebSearchGroup(models, model, currentModelID); ok {
				return currentModelID
			}
			return ""
		}
	}
	return ""
}

// antigravityStaticWebSearchGroup reports whether a thinking-group variant
// inherits static native web search support from a sibling model in the same
// group. An explicit native_capabilities.web_search=false on the model vetoes
// inheritance.
func antigravityStaticWebSearchGroup(models []*ModelInfo, model *ModelInfo, modelID string) (string, bool) {
	if modelID == "" {
		return "", false
	}
	if model != nil && model.NativeCapabilities != nil && model.NativeCapabilities.WebSearch != nil && !*model.NativeCapabilities.WebSearch {
		return "", false
	}
	group := antigravityThinkingGroupPrefix(modelID)
	if group == "" {
		return "", false
	}
	for _, candidate := range models {
		if candidate == nil {
			continue
		}
		id := normalizeAntigravityCapabilityModelID(candidate.ID)
		if id == "" || id == modelID {
			continue
		}
		if id != group && antigravityThinkingGroupPrefix(id) != group {
			continue
		}
		if candidate.NativeCapabilities != nil && candidate.NativeCapabilities.WebSearch != nil {
			if *candidate.NativeCapabilities.WebSearch {
				return id, true
			}
			continue
		}
		if candidate.SupportsWebSearch {
			return id, true
		}
	}
	return "", false
}

// antigravityThinkingGroupPrefix strips a trailing thinking-level suffix such
// as -high, -xhigh, or -thinking to recover the shared model family ID.
func antigravityThinkingGroupPrefix(modelID string) string {
	modelID = strings.TrimSpace(modelID)
	for _, suffix := range []string{"-xhigh", "-high", "-medium", "-low", "-minimal", "-thinking", "-tiered"} {
		if strings.HasSuffix(modelID, suffix) {
			return strings.TrimSuffix(modelID, suffix)
		}
	}
	return ""
}

func normalizeAntigravityCapabilityModelID(modelID string) string {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	if open := strings.LastIndex(modelID, "("); open >= 0 && strings.HasSuffix(modelID, ")") {
		modelID = strings.TrimSpace(modelID[:open])
	}
	return modelID
}

// GetCodeArtsModels returns the standard CodeArts model definitions.
// CodeArts is Huawei Cloud's AI development platform providing code assistance.
func GetCodeArtsModels() []*ModelInfo {
	now := int64(1748044800) // 2025-05-24
	return []*ModelInfo{
		{
			ID:                  "glm-5.3-flash",
			Object:              "model",
			Created:             now,
			OwnedBy:             "codearts",
			Type:                "codearts",
			DisplayName:         "GLM-5.3 Flash",
			Description:         "GLM-5.3 Flash via CodeArts",
			ContextLength:       1048576,
			MaxCompletionTokens: 131072,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "deepseek-v4-pro",
			Object:              "model",
			Created:             now,
			OwnedBy:             "codearts",
			Type:                "codearts",
			DisplayName:         "DeepSeek V4 Pro",
			Description:         "DeepSeek V4 Pro via CodeArts",
			ContextLength:       1048576,
			MaxCompletionTokens: 393216,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "deepseek-v4-flash",
			Object:              "model",
			Created:             now,
			OwnedBy:             "codearts",
			Type:                "codearts",
			DisplayName:         "DeepSeek V4 Flash",
			Description:         "DeepSeek V4 Flash via CodeArts",
			ContextLength:       131072,
			MaxCompletionTokens: 131072,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "glm-5.1",
			Object:              "model",
			Created:             now,
			OwnedBy:             "codearts",
			Type:                "codearts",
			DisplayName:         "GLM-5.1",
			Description:         "GLM-5.1 via CodeArts",
			ContextLength:       202752,
			MaxCompletionTokens: 131072,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "qwen3-vl-235b",
			Object:              "model",
			Created:             now,
			OwnedBy:             "codearts",
			Type:                "codearts",
			DisplayName:         "Qwen3-VL-235B",
			Description:         "Qwen3-VL-235B via CodeArts",
			ContextLength:       131072,
			MaxCompletionTokens: 65536,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
	}
}

// GetGitlabModels returns the standard GitLab model definitions.
// GitLab Duo Agent Platform supports multiple Claude and GPT-5 models.
// See: https://docs.gitlab.com/user/duo_agent_platform/model_selection/
func GetGitlabModels() []*ModelInfo {
	now := int64(1748044800) // 2025-05-24
	return []*ModelInfo{
		// Base model
		{
			ID:                  "gitlab-duo",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo",
			Description:         "GitLab Duo base model",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		// Claude Opus models
		{
			ID:                  "duo-chat-opus-4-6",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (Claude Opus 4.6)",
			Description:         "Claude Opus 4.6 via GitLab Duo",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "max"}},
		},
		{
			ID:                  "duo-chat-opus-4-5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (Claude Opus 4.5)",
			Description:         "Claude Opus 4.5 via GitLab Duo",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "max"}},
		},
		// Claude Sonnet models
		{
			ID:                  "duo-chat-sonnet-4-6",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (Claude Sonnet 4.6)",
			Description:         "Claude Sonnet 4.6 via GitLab Duo",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:                  "duo-chat-sonnet-4-5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (Claude Sonnet 4.5)",
			Description:         "Claude Sonnet 4.5 via GitLab Duo",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		// Claude Haiku models
		{
			ID:                  "duo-chat-haiku-4-5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (Claude Haiku 4.5)",
			Description:         "Claude Haiku 4.5 via GitLab Duo",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "duo-chat-haiku-4-6",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo Alias",
			Description:         "GitLab Duo Alias (Haiku 4.6)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		// GPT-5 models
		{
			ID:                  "duo-chat-gpt-5-1",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (GPT-5.1)",
			Description:         "GPT-5.1 via GitLab Duo",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},
		{
			ID:                  "duo-chat-gpt-5-mini",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (GPT-5 Mini)",
			Description:         "GPT-5 Mini via GitLab Duo",
			ContextLength:       128000,
			MaxCompletionTokens: 16384,
			SupportedEndpoints:  []string{"/chat/completions"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},
		{
			ID:                  "duo-chat-gpt-5-2",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (GPT-5.2)",
			Description:         "GPT-5.2 via GitLab Duo",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},
		{
			ID:                  "duo-chat-gpt-5-2-codex",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (GPT-5.2 Codex)",
			Description:         "GPT-5.2 Codex via GitLab Duo",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},
		{
			ID:                  "duo-chat-gpt-5-codex",
			Object:              "model",
			Created:             now,
			OwnedBy:             "gitlab",
			Type:                "gitlab",
			DisplayName:         "GitLab Duo (GPT-5 Codex)",
			Description:         "GPT-5 Codex via GitLab Duo",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},
	}
}

// GetQoderModels returns the available models for the Qoder provider.
func GetQoderModels() []*ModelInfo {
	now := int64(1748044800) // 2025-05-24
	return []*ModelInfo{
		{
			ID:          "auto",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Auto",
			Description: "Automatic model selection",
		},
		{
			ID:          "ultimate",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Ultimate",
			Description: "Qoder Ultimate tier model",
		},
		{
			ID:          "performance",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Performance",
			Description: "Qoder Performance tier model",
		},
		{
			ID:          "efficient",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Efficient",
			Description: "Qoder Efficient tier model",
		},
		{
			ID:          "smodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Sonus",
			Description: "Sonus via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "cmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Cantus",
			Description: "Cantus via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "qmodel_38max",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Qwen3.8-Max",
			Description: "Qwen 3.8 Max via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "qfmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Qwen3.8-Flash",
			Description: "Qwen 3.8 Flash via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "qmodel_latest",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Qwen3.7-Max",
			Description: "Qwen 3.7 Max via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "qmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Qwen3.7-Plus",
			Description: "Qwen 3.7 Plus via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "kmodel_latest",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Kimi-K3",
			Description: "Kimi K3 via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "kmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "Kimi-K2.8-Code",
			Description: "Kimi K2.8 Code via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "gmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "GLM-5.3",
			Description: "GLM 5.3 via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "gfmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "GLM-5.3-Flash",
			Description: "GLM 5.3 Flash via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "dmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "DeepSeek-V4-Pro",
			Description: "DeepSeek V4 Pro via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:          "dfmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "DeepSeek-Flash",
			Description: "DeepSeek Flash via Qoder",
			Thinking:    &ThinkingSupport{Levels: []string{"high", "max"}},
		},
		{
			ID:          "mmodel",
			Object:      "model",
			Created:     now,
			OwnedBy:     "qoder",
			Type:        "qoder",
			DisplayName: "MiniMax-M3",
			Description: "MiniMax M3 via Qoder",
		},
	}
}

// GetCodeBuddyModels returns the available models for CodeBuddy (Tencent).
// These models are served through the copilot.tencent.com API.
func GetCodeBuddyModels() []*ModelInfo {
	now := int64(1748044800)
	return []*ModelInfo{
		{
			ID: "auto", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "Auto", Description: "Automatic model selection via CodeBuddy",
			ContextLength: 168000, MaxCompletionTokens: 32000, SupportedEndpoints: []string{"/chat/completions"},
			SupportedInputModalities: []string{"TEXT", "IMAGE"},
		},
		{
			ID: "hy3-preview", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "Hy3 Preview", Description: "Hunyuan thinking model with enhanced reasoning capabilities via CodeBuddy",
			ContextLength: 192000, MaxCompletionTokens: 64000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID: "glm-5v-turbo", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "GLM-5v Turbo", Description: "Native multimodal model via CodeBuddy",
			ContextLength: 200000, MaxCompletionTokens: 38000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking:                 &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
			SupportedInputModalities: []string{"TEXT", "IMAGE"},
		},
		{
			ID: "glm-5.3", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "GLM-5.3", Description: "GLM-5.3 via CodeBuddy",
			ContextLength: 200000, MaxCompletionTokens: 48000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID: "glm-5.2", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "GLM-5.2", Description: "GLM-5.2 via CodeBuddy",
			ContextLength: 200000, MaxCompletionTokens: 48000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID: "glm-5.1", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "GLM-5.1", Description: "GLM-5.1 via CodeBuddy",
			ContextLength: 200000, MaxCompletionTokens: 48000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID: "glm-5.0-turbo", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "GLM-5.0 Turbo", Description: "GLM-5.0 Turbo via CodeBuddy",
			ContextLength: 200000, MaxCompletionTokens: 48000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID: "glm-4.6", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "GLM-4.6", Description: "GLM-4.6 via CodeBuddy",
			ContextLength: 128000, MaxCompletionTokens: 32000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID: "kimi-k3-1", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "Kimi K3", Description: "Kimi K3 via CodeBuddy",
			ContextLength: 256000, MaxCompletionTokens: 32000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking:                 &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
			SupportedInputModalities: []string{"TEXT", "IMAGE"},
		},
		{
			ID: "kimi-k2.7", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "Kimi K2.7", Description: "Kimi K2.7 via CodeBuddy",
			ContextLength: 256000, MaxCompletionTokens: 32000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking:                 &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
			SupportedInputModalities: []string{"TEXT", "IMAGE"},
		},
		{
			ID: "kimi-k2.6", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "Kimi K2.6", Description: "Kimi K2.6 via CodeBuddy",
			ContextLength: 256000, MaxCompletionTokens: 32000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking:                 &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
			SupportedInputModalities: []string{"TEXT", "IMAGE"},
		},
		{
			ID: "kimi-k2.5", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "Kimi K2.5", Description: "Kimi K2.5 via CodeBuddy",
			ContextLength: 256000, MaxCompletionTokens: 32000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking:                 &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
			SupportedInputModalities: []string{"TEXT", "IMAGE"},
		},
		{
			ID: "kimi-k2.5-v", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "Kimi-K2.5-V", Description: "Kimi K2.5-V via CodeBuddy",
			ContextLength: 256000, MaxCompletionTokens: 32000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking:                 &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
			SupportedInputModalities: []string{"TEXT", "IMAGE"},
		},
		{
			ID: "deepseek-v4-flash", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "DeepSeek V4 Flash", Description: "DeepSeek V4 Flash via CodeBuddy",
			ContextLength: 1000000, MaxCompletionTokens: 50000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking: &ThinkingSupport{Levels: []string{"high", "max"}},
		},
		{
			ID: "deepseek-v4-pro", Object: "model", Created: now, OwnedBy: "tencent",
			Type: "codebuddy", DisplayName: "DeepSeek V4 Pro", Description: "DeepSeek V4 Pro via CodeBuddy",
			ContextLength: 128000, MaxCompletionTokens: 32000, SupportedEndpoints: []string{"/chat/completions"},
			Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
	}
}

// GetCodeBuddyAIModels returns the available models for CodeBuddy AI (www.codebuddy.ai IDE).
func GetCodeBuddyAIModels() []*ModelInfo {
	now := int64(1748044800)
	return []*ModelInfo{
		{
			ID: "default-model", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "Auto", Description: "Automatic model selection via CodeBuddy AI",
			ContextLength: 128000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "fast-model", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "Fast", Description: "Fast model via CodeBuddy AI",
			ContextLength: 128000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "balanced-model", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "Balanced", Description: "Balanced model via CodeBuddy AI",
			ContextLength: 128000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "primary-model", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "Primary", Description: "Primary model via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "deep-model", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "Deep", Description: "Deep thinking model via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "gpt-5.6-sol", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "GPT-5.6-Sol", Description: "GPT-5.6 Sol via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "gpt-5.6-terra", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "GPT-5.6-Terra", Description: "GPT-5.6 Terra via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "gpt-5.6-luna", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "GPT-5.6-Luna", Description: "GPT-5.6 Luna via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "gpt-5.5", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "GPT-5.5", Description: "GPT-5.5 via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "gpt-5.4", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "GPT-5.4", Description: "GPT-5.4 via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "gpt-5.3-codex", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "GPT-5.3-Codex", Description: "GPT-5.3 Codex via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "gemini-3.5-flash", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "Gemini-3.5-Flash", Description: "Gemini 3.5 Flash via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "glm-5.3", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "GLM-5.3", Description: "GLM-5.3 via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "glm-5.2", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "GLM-5.2", Description: "GLM-5.2 via CodeBuddy AI",
			ContextLength: 200000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "kimi-k3", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "Kimi-K3", Description: "Kimi K3 via CodeBuddy AI",
			ContextLength: 256000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "kimi-k2.6", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "Kimi-K2.6", Description: "Kimi K2.6 via CodeBuddy AI",
			ContextLength: 256000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
		{
			ID: "minimax-m3", Object: "model", Created: now, OwnedBy: "codebuddy-ai",
			Type: "codebuddy-ai", DisplayName: "MiniMax-M3", Description: "MiniMax M3 via CodeBuddy AI",
			ContextLength: 128000, MaxCompletionTokens: 32768, SupportedEndpoints: []string{"/chat/completions"},
		},
	}
}

// GetXAIModels returns the standard xAI Grok model definitions.
func GetXAIModels() []*ModelInfo {
	return WithXAIBuiltins(cloneModelInfos(getModels().XAI))
}

// WithCodexBuiltins injects hard-coded Codex-only model definitions that should
// not depend on remote models.json updates. Built-ins replace any matching IDs
// already present in the provided slice.
func WithCodexBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models,
		codexBuiltinImageModelInfo(),
		codexBuiltinImage25FlareModelInfo(),
		codexBuiltinImage25SunburstModelInfo(),
		codexBuiltinImage25ModelInfo(),
		codexBuiltinImage26FlareModelInfo(),
		codexBuiltinImage26SunburstModelInfo(),
		codexBuiltinImage26ModelInfo(),
	)
}

// WithXAIBuiltins injects hard-coded xAI image, video, and speech model definitions
// that should not depend on remote models.json updates.
func WithXAIBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models, xaiBuiltinImageModelInfo(), xaiBuiltinImageQualityModelInfo(), xaiBuiltinImage20ModelInfo(), xaiBuiltinVideoModelInfo(), xaiBuiltinVideo15ModelInfo(), xaiBuiltinVideo15PreviewModelInfo(), xaiBuiltinSpeechModelInfo(), xaiBuiltinSpeechVoiceModelInfo())
}

func codexBuiltinImageModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImageModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2",
		Version:     codexBuiltinImageModelID,
	}
}

func codexBuiltinImage25FlareModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25FlareModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5 Flare",
		Version:     codexBuiltinImage25FlareModelID,
	}
}

func codexBuiltinImage25SunburstModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25SunburstModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5 Sunburst",
		Version:     codexBuiltinImage25SunburstModelID,
	}
}

func codexBuiltinImage25ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25ModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5",
		Version:     codexBuiltinImage25ModelID,
	}
}

func codexBuiltinImage26FlareModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26FlareModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6 Flare",
		Version:     codexBuiltinImage26FlareModelID,
	}
}

func codexBuiltinImage26SunburstModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26SunburstModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6 Sunburst",
		Version:     codexBuiltinImage26SunburstModelID,
	}
}

func codexBuiltinImage26ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26ModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6",
		Version:     codexBuiltinImage26ModelID,
	}
}

func xaiBuiltinImageModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImageModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image",
		Name:        xaiBuiltinImageModelID,
		Description: "xAI Grok image generation model.",
	}
}

func xaiBuiltinImageQualityModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImageQualityModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image Quality",
		Name:        xaiBuiltinImageQualityModelID,
		Description: "xAI Grok higher-fidelity image generation model.",
	}
}

func xaiBuiltinImage20ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImage20ModelID,
		Object:      "model",
		Created:     1786060800, // 2026-08-07
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image 2.0",
		Name:        xaiBuiltinImage20ModelID,
		Description: "xAI Grok image generation model.",
	}
}

func xaiBuiltinVideoModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideoModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video",
		Name:        xaiBuiltinVideoModelID,
		Description: "xAI Grok video generation model.",
	}
}

func xaiBuiltinVideo15ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideo15ModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video 1.5",
		Name:        xaiBuiltinVideo15ModelID,
		Description: "xAI Grok video 1.5 generation model.",
	}
}

func xaiBuiltinVideo15PreviewModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideo15PreviewAlias,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video 1.5 Preview",
		Name:        xaiBuiltinVideo15PreviewAlias,
		Description: "Compatibility alias for the xAI Grok video generation model.",
	}
}

func xaiBuiltinSpeechModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinSpeechModelID,
		Object:      "model",
		Created:     1773619200, // 2026-03-16
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok TTS",
		Name:        xaiBuiltinSpeechModelID,
		Description: "xAI Grok unary text-to-speech model.",
	}
}

func xaiBuiltinSpeechVoiceModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinSpeechVoiceModelID,
		Object:      "model",
		Created:     1773619200, // 2026-03-16
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Voice TTS 1.0",
		Name:        xaiBuiltinSpeechVoiceModelID,
		Description: "xAI Grok unary text-to-speech model.",
	}
}

func upsertModelInfos(models []*ModelInfo, extras ...*ModelInfo) []*ModelInfo {
	if len(extras) == 0 {
		return models
	}

	extraIDs := make(map[string]struct{}, len(extras))
	extraList := make([]*ModelInfo, 0, len(extras))
	for _, extra := range extras {
		if extra == nil {
			continue
		}
		id := strings.TrimSpace(extra.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, exists := extraIDs[key]; exists {
			continue
		}
		extraIDs[key] = struct{}{}
		extraList = append(extraList, cloneModelInfo(extra))
	}

	if len(extraList) == 0 {
		return models
	}

	filtered := make([]*ModelInfo, 0, len(models)+len(extraList))
	for _, model := range models {
		if model == nil {
			continue
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			continue
		}
		if _, exists := extraIDs[strings.ToLower(id)]; exists {
			continue
		}
		filtered = append(filtered, model)
	}

	filtered = append(filtered, extraList...)
	return filtered
}

// cloneModelInfos returns a shallow copy of the slice with each element deep-cloned.
func cloneModelInfos(models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]*ModelInfo, len(models))
	for i, m := range models {
		out[i] = cloneModelInfo(m)
	}
	return out
}

// GetStaticModelDefinitionsByChannel returns static model definitions for a given channel/provider.
// It returns nil when the channel is unknown.
//
// Supported channels:
//   - claude
//   - gemini
//   - vertex
//   - gemini-cli
//   - aistudio
//   - codex
//   - kimi
//   - kilo
//   - github-copilot
//   - amazonq
//   - antigravity (returns static overrides only)
//   - bt (BaoTa Panel; dynamically fetched with static fallbacks)
//   - xai
func GetStaticModelDefinitionsByChannel(channel string) []*ModelInfo {
	key := strings.ToLower(strings.TrimSpace(channel))
	switch key {
	case "claude":
		return GetClaudeModels()
	case "gemini":
		return GetGeminiModels()
	case "vertex":
		return GetGeminiVertexModels()
	case "gemini-cli":
		return GetGeminiCLIModels()
	case "aistudio":
		return GetAIStudioModels()
	case "codex":
		return GetCodexProModels()
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		return GetKimiModels()
	case "github-copilot":
		return GetGitHubCopilotModels()
	case "kiro":
		return GetKiroModels()
	case "kilo":
		return GetKiloModels()
	case "commandcode":
		return GetCommandCodeModels()
	case "amazonq":
		return GetAmazonQModels()
	case "antigravity":
		return GetAntigravityModels()
	case "qoder":
		return GetQoderModels()
	case "bt":
		return GetBTModels()
	case "codebuddy":
		return GetCodeBuddyModels()
	case "codebuddy-ai":
		return GetCodeBuddyAIModels()
	case "cursor":
		return GetCursorModels()
	case "codearts":
		return GetCodeArtsModels()
	case "gitlab":
		return GetGitlabModels()
	case "freebuff":
		return GetFreebuffModels()
	case "xai", "x-ai", "grok":
		return GetXAIModels()
	case "devin", "cognition":
		return GetDevinModels()
	case "lobsterai", "lobster", "youdao":
		return GetLobsterAIModels()
	case "alysis":
		return GetAlysisModels()
	case "qwenwork", "qwork":
		return GetQwenworkModels()
	case "meta", "muse":
		return GetMetaModels()
	default:
		return nil
	}
}

// LookupStaticModelInfoByChannel resolves one static model definition scoped to
// a channel, so a provider-specific catalog entry cannot be shadowed by another
// channel's definition of the same model ID.
func LookupStaticModelInfoByChannel(modelID, channel string) *ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}
	for _, model := range GetStaticModelDefinitionsByChannel(channel) {
		if model != nil && model.ID == modelID {
			return model
		}
	}
	return nil
}

// GetBTModels returns the BaoTa (BT Panel) model definitions.
// Models are dynamically fetched at runtime via FetchBTModels; these static
// entries provide fallback metadata for model listing and alias configuration.
func GetBTModels() []*ModelInfo {
	now := int64(1745548800) // 2025-04-25
	return []*ModelInfo{
		{ID: "ernie-4.5-21b-a3b-thinking", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "ERNIE 4.5 21B A3B Thinking", Description: "Baidu ERNIE 4.5 thinking model via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192, Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}}},
		{ID: "ernie-x1-turbo-32k-preview", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "ERNIE X1 Turbo 32K Preview", Description: "Baidu ERNIE X1 Turbo via BaoTa", ContextLength: 32768, MaxCompletionTokens: 8192},
		{ID: "ernie-x1.1", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "ERNIE X1.1", Description: "Baidu ERNIE X1.1 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "ernie-5.0", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "ERNIE 5.0", Description: "Baidu ERNIE 5.0 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 16384},
		{ID: "ernie-5.0-thinking-preview", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "ERNIE 5.0 Thinking Preview", Description: "Baidu ERNIE 5.0 thinking model via BaoTa", ContextLength: 128000, MaxCompletionTokens: 16384, Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}}},
		{ID: "hunyuan-2.0-instruct-20251111", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Hunyuan 2.0 Instruct", Description: "Tencent Hunyuan 2.0 Instruct via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "hunyuan-2.0-thinking-20251109", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Hunyuan 2.0 Thinking", Description: "Tencent Hunyuan 2.0 thinking model via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192, Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}}},
		{ID: "deepseek-r1-250528", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "DeepSeek R1 250528", Description: "DeepSeek R1 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 16384, Thinking: &ThinkingSupport{Levels: []string{"low", "medium", "high"}}},
		{ID: "deepseek-v3-2-251201", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "DeepSeek V3.2 251201", Description: "DeepSeek V3.2 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "glm-4-7-251222", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "GLM-4.7 251222", Description: "Zhipu GLM-4.7 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "doubao-seed-2-0-code-preview-260215", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Doubao Seed 2.0 Code Preview", Description: "ByteDance Doubao Seed 2.0 Code via BaoTa", ContextLength: 128000, MaxCompletionTokens: 16384},
		{ID: "doubao-seed-2-0-mini-260215", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Doubao Seed 2.0 Mini", Description: "ByteDance Doubao Seed 2.0 Mini via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "doubao-seed-2-0-lite-260215", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Doubao Seed 2.0 Lite", Description: "ByteDance Doubao Seed 2.0 Lite via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "doubao-seed-2-0-pro-260215", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Doubao Seed 2.0 Pro", Description: "ByteDance Doubao Seed 2.0 Pro via BaoTa", ContextLength: 128000, MaxCompletionTokens: 16384},
		{ID: "text-embedding-v4", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Text Embedding V4", Description: "Baidu Text Embedding V4 via BaoTa"},
		{ID: "kimi-k2.5", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Kimi K2.5", Description: "Moonshot Kimi K2.5 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 16384},
		{ID: "deepseek-v3.2", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "DeepSeek V3.2", Description: "DeepSeek V3.2 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "qwen-max-2025-01-25", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen Max 2025-01-25", Description: "Alibaba Qwen Max via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "glm-5", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "GLM-5", Description: "Zhipu GLM-5 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 16384},
		{ID: "qwen-flash", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen Flash", Description: "Alibaba Qwen Flash via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "qwen-plus", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen Plus", Description: "Alibaba Qwen Plus via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "doubao-seed-1-8-251228", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Doubao Seed 1.8 251228", Description: "ByteDance Doubao Seed 1.8 via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "qwen-plus-2025-12-01", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen Plus 2025-12-01", Description: "Alibaba Qwen Plus via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "deepseek-v4-flash", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "DeepSeek V4 Flash", Description: "DeepSeek V4 Flash via BaoTa", ContextLength: 1000000, MaxCompletionTokens: 384000},
		{ID: "deepseek-v4-pro", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "DeepSeek V4 Pro", Description: "DeepSeek V4 Pro via BaoTa", ContextLength: 1000000, MaxCompletionTokens: 384000},
		{ID: "qwen3.5-plus", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen3.5 Plus", Description: "Alibaba Qwen3.5 Plus via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "qwen3.5-flash", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen3.5 Flash", Description: "Alibaba Qwen3.5 Flash via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "qwen3-coder-flash", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen3 Coder Flash", Description: "Alibaba Qwen3 Coder Flash via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "qwen3-coder-plus", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen3 Coder Plus", Description: "Alibaba Qwen3 Coder Plus via BaoTa", ContextLength: 128000, MaxCompletionTokens: 16384},
		{ID: "qwen3.6-plus", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen3.6 Plus", Description: "Alibaba Qwen3.6 Plus via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "qwen3-max", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen3 Max", Description: "Alibaba Qwen3 Max via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
		{ID: "qwen3-max-2026-01-23", Object: "model", Created: now, OwnedBy: "bt", Type: "bt", DisplayName: "Qwen3 Max 2026-01-23", Description: "Alibaba Qwen3 Max via BaoTa", ContextLength: 128000, MaxCompletionTokens: 8192},
	}
}

// GetCursorModels returns the fallback Cursor model definitions.
func GetCursorModels() []*ModelInfo {
	return []*ModelInfo{
		{ID: "composer-2", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Composer 2", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "claude-4-sonnet", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Claude 4 Sonnet", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "claude-3.5-sonnet", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Claude 3.5 Sonnet", ContextLength: 200000, MaxCompletionTokens: 8192},
		{ID: "gpt-4o", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "GPT-4o", ContextLength: 128000, MaxCompletionTokens: 16384},
		{ID: "cursor-small", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Cursor Small", ContextLength: 200000, MaxCompletionTokens: 64000},
		{ID: "gemini-2.5-pro", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Gemini 2.5 Pro", ContextLength: 1000000, MaxCompletionTokens: 65536, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
	}
}

func GetGLMStaticModels() []*ModelInfo {
	now := int64(1748044800)
	return []*ModelInfo{
		{
			ID:                  "glm-4.6",
			Object:              "model",
			Created:             now,
			OwnedBy:             "zhipu",
			Type:                "glm",
			DisplayName:         "GLM-4.6",
			Description:         "GLM-4.6 static model definition",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
	}
}

// LookupStaticModelInfo searches all static model definitions for a model by ID.
// Returns nil if no matching model is found.
func LookupStaticModelInfo(modelID string) *ModelInfo {
	if modelID == "" {
		return nil
	}

	data := getModels()
	allModels := [][]*ModelInfo{
		data.Claude,
		data.Gemini,
		data.Vertex,
		data.GeminiCLI,
		data.AIStudio,
		data.CodexPro,
		data.Kimi,
		data.Antigravity,
		GetQoderModels(),
		GetGitHubCopilotModels(),
		GetKiroModels(),
		GetKiloModels(),
		GetCommandCodeModels(),
		GetAmazonQModels(),
		GetCodeBuddyModels(),
		GetCodeBuddyAIModels(),
		GetCodeArtsModels(),
		GetGLMStaticModels(),
		GetGitlabModels(),
		GetCursorModels(),
		data.XAI,
		data.Meta,
	}
	for _, models := range allModels {
		for _, m := range models {
			if m != nil && m.ID == modelID {
				return cloneModelInfo(m)
			}
		}
	}

	// Dated and bracketed Claude variants (claude-sonnet-5-5-20261001,
	// claude-opus-5-5[1m]) share the capabilities of their catalog entry.
	for _, familyID := range claudeFamilyModelIDs(modelID) {
		for _, m := range data.Claude {
			if m != nil && m.ID == familyID {
				return cloneModelInfo(m)
			}
		}
	}

	return nil
}

// claudeFamilyModelIDs returns the catalog IDs a Claude model variant may belong
// to: without a "[...]" context suffix, then also without a "-YYYYMMDD" date.
func claudeFamilyModelIDs(modelID string) []string {
	if !strings.HasPrefix(modelID, "claude-") {
		return nil
	}
	var ids []string
	base := modelID
	if i := strings.IndexByte(base, '['); i > 0 && strings.HasSuffix(base, "]") {
		base = base[:i]
		ids = append(ids, base)
	}
	if n := len(base); n > 9 && base[n-9] == '-' && isEightDigits(base[n-8:]) {
		ids = append(ids, base[:n-9])
	}
	return ids
}

func isEightDigits(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// defaultCopilotClaudeContextLength is the conservative prompt token limit for
// Claude models accessed via the GitHub Copilot API. Individual accounts are
// capped at 128K; business accounts at 168K. When the dynamic /models API fetch
// succeeds, the real per-account limit overrides this value. This constant is
// only used as a safe fallback.
const defaultCopilotClaudeContextLength = 128000

// GetGitHubCopilotModels returns the static GitHub Copilot model definitions.
// These models are available through the GitHub Copilot API at api.githubcopilot.com.
// Runtime model registration prefers the dynamic /models API and falls back to this
// list, so it mirrors the shipped catalog plus entries that upstream retired but
// existing accounts may still resolve.
func GetGitHubCopilotModels() []*ModelInfo {
	now := int64(1732752000) // 2024-11-27
	copilotClaudeEndpoints := []string{"/chat/completions", "/messages"}

	return []*ModelInfo{
		{
			ID:                  "claude-fable-5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Fable 5",
			Description:         "Claude Fable 5 via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "claude-fable-5.1",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Fable 5.1",
			Description:         "Claude Fable 5.1 via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "claude-fable-5.2",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Fable 5.2",
			Description:         "Claude Fable 5.2 via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "claude-haiku-4.5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Haiku 4.5",
			Description:         "Claude Haiku 4.5 via GitHub Copilot",
			ContextLength:       144000,
			MaxCompletionTokens: 32000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true},
		},
		{
			ID:                  "claude-haiku-5.5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Haiku 5.5",
			Description:         "Claude Haiku 5.5 via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "claude-opus-4.8-fast",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Opus 4.8 (fast mode)",
			Description:         "Claude Opus 4.8 (fast mode) via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}, ZeroAllowed: true},
		},
		{
			ID:                  "claude-opus-5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Opus 5",
			Description:         "Claude Opus 5 via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}, ZeroAllowed: true},
		},
		{
			ID:                  "claude-opus-5.5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Opus 5.5",
			Description:         "Claude Opus 5.5 via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "claude-sonnet-5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Sonnet 5",
			Description:         "Claude Sonnet 5 via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}, ZeroAllowed: true},
		},
		{
			ID:                  "claude-sonnet-5.5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Sonnet 5.5",
			Description:         "Claude Sonnet 5.5 via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/messages"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "gemini-4-argon",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Gemini 4 Argon",
			Description:         "Gemini 4 Argon via GitHub Copilot",
			ContextLength:       1048576,
			MaxCompletionTokens: 65536,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:                  "gemini-4-carbon",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Gemini 4 Carbon",
			Description:         "Gemini 4 Carbon via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:                  "gemini-4-hydrogen",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Gemini 4 Hydrogen",
			Description:         "Gemini 4 Hydrogen via GitHub Copilot",
			ContextLength:       1048576,
			MaxCompletionTokens: 65536,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:                  "gemini-4-neon",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Gemini 4 Neon",
			Description:         "Gemini 4 Neon via GitHub Copilot",
			ContextLength:       1048576,
			MaxCompletionTokens: 65536,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:                  "kimi-k3",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Kimi K3",
			Description:         "Kimi K3 via GitHub Copilot",
			ContextLength:       1048576,
			MaxCompletionTokens: 131072,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "high", "max"}},
		},
		{
			ID:                  "gpt-5.3-codex",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-5.3-Codex",
			Description:         "GPT-5.3-Codex via GitHub Copilot",
			ContextLength:       400000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh"}},
		},
		{
			ID:                  "gpt-5.6-luna",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-5.6 Luna",
			Description:         "GPT-5.6 Luna via GitHub Copilot",
			ContextLength:       1050000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh", "max"}, ZeroAllowed: true},
		},
		{
			ID:                  "gpt-5.6-sol",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-5.6 Sol",
			Description:         "GPT-5.6 Sol via GitHub Copilot",
			ContextLength:       1050000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh", "max"}, ZeroAllowed: true},
		},
		{
			ID:                  "gpt-6-astra",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-6 Astra",
			Description:         "GPT-6 Astra via GitHub Copilot",
			ContextLength:       1050000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "gpt-6-luna",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-6 Luna",
			Description:         "GPT-6 Luna via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh", "max"}, ZeroAllowed: true},
		},
		{
			ID:                  "gpt-6-sol",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-6 Sol",
			Description:         "GPT-6 Sol via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh", "max"}, ZeroAllowed: true},
		},
		{
			ID:                  "gpt-6.1-sol",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-6.1 Sol",
			Description:         "GPT-6.1 Sol via GitHub Copilot",
			ContextLength:       1050000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "gpt-6.1-terra",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-6.1 Terra",
			Description:         "GPT-6.1 Terra via GitHub Copilot",
			ContextLength:       1000000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "gpt-6.2-astra",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-6.2 Astra",
			Description:         "GPT-6.2 Astra via GitHub Copilot",
			ContextLength:       1050000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "gpt-6.2-sol",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-6.2 Sol",
			Description:         "GPT-6.2 Sol via GitHub Copilot",
			ContextLength:       1050000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "grok-4.6",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Grok 4.6",
			Description:         "Grok 4.6 via GitHub Copilot",
			ContextLength:       500000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh"}},
		},
		{
			ID:                  "grok-4.7",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Grok 4.7",
			Description:         "Grok 4.7 via GitHub Copilot",
			ContextLength:       500000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh"}},
		},
		{
			ID:                  "mai-code-1.1-flash",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "MAI-Code-1.1-Flash",
			Description:         "MAI-Code-1.1-Flash via GitHub Copilot",
			ContextLength:       256000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		{
			ID:                  "mai-code-2",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "MAI Code 2",
			Description:         "MAI Code 2 via GitHub Copilot",
			ContextLength:       1050000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "mai-code-2-flash",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "MAI Code 2 Flash",
			Description:         "MAI Code 2 Flash via GitHub Copilot",
			ContextLength:       1050000,
			MaxCompletionTokens: 128000,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},

		// Retained legacy entries.
		{
			ID:                  "gpt-5-mini",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-5 Mini",
			Description:         "OpenAI GPT-5 Mini via GitHub Copilot",
			ContextLength:       128000,
			MaxCompletionTokens: 16384,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},

		{
			ID:                  "gpt-5.4-mini",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-5.4 mini",
			Description:         "OpenAI GPT-5.4 mini via GitHub Copilot",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},

		{
			ID:                  "claude-sonnet-4.5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Sonnet 4.5",
			Description:         "Anthropic Claude Sonnet 4.5 via GitHub Copilot",
			ContextLength:       defaultCopilotClaudeContextLength,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  copilotClaudeEndpoints,
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},

		{
			ID:                  "claude-sonnet-4.6",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Sonnet 4.6",
			Description:         "Anthropic Claude Sonnet 4.6 via GitHub Copilot",
			ContextLength:       defaultCopilotClaudeContextLength,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  copilotClaudeEndpoints,
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},

		{
			ID:                  "gpt-5.2",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-5.2",
			Description:         "OpenAI GPT-5.2 via GitHub Copilot",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions", "/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},

		{
			ID:                  "gpt-5.4",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-5.4",
			Description:         "OpenAI GPT-5.4 via GitHub Copilot",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},

		{
			ID:                  "gpt-5.5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "GPT-5.5",
			Description:         "OpenAI GPT-5.5 via GitHub Copilot",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/responses"},
			Thinking:            &ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
		},

		{
			ID:                  "claude-opus-4.7",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Opus 4.7",
			Description:         "Anthropic Claude Opus 4.7 via GitHub Copilot",
			ContextLength:       defaultCopilotClaudeContextLength,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  copilotClaudeEndpoints,
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},

		{
			ID:                  "claude-opus-4.8",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Opus 4.8",
			Description:         "Anthropic Claude Opus 4.8 via GitHub Copilot",
			ContextLength:       defaultCopilotClaudeContextLength,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  copilotClaudeEndpoints,
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
		// --- Max tier additions ---

		{
			ID:                  "claude-opus-4.6",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Opus 4.6",
			Description:         "Anthropic Claude Opus 4.6 via GitHub Copilot",
			ContextLength:       defaultCopilotClaudeContextLength,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  copilotClaudeEndpoints,
			Thinking:            &ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		},
	}
}

// GetGitHubCopilotAutoModel returns the virtual model for GitHub's server-side Auto router.
func GetGitHubCopilotAutoModel() *ModelInfo {
	return &ModelInfo{
		ID:                  "gh-auto",
		Object:              "model",
		Created:             1732752000,
		OwnedBy:             "github-copilot",
		Type:                "github-copilot",
		DisplayName:         "GitHub Copilot Auto",
		Description:         "GitHub Copilot server-side automatic model routing",
		ContextLength:       128000,
		MaxCompletionTokens: 64000,
		SupportedEndpoints:  []string{"/github/chat/threads/{thread_id}/messages"},
	}
}

// CommandCodeThinkingSupport returns the reasoning effort levels supported by
// Command Code models. Used for both the static fallback definitions and the
// dynamically fetched model catalog so thinking config validation is uniform.
func CommandCodeThinkingSupport() *ThinkingSupport {
	return &ThinkingSupport{
		Levels: []string{"low", "medium", "high", "xhigh", "max"},
	}
}

// GetCommandCodeModels returns the minimal Command Code fallback model definitions.
// The full catalog is fetched dynamically at runtime via FetchCommandCodeModels
// (GET /provider/v1/models); these entries only serve as fallback metadata when
// the dynamic fetch fails.
func GetCommandCodeModels() []*ModelInfo {
	return []*ModelInfo{
		{
			ID:                  "claude-sonnet-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "commandcode",
			Type:                "commandcode",
			DisplayName:         "Claude Sonnet 5",
			Description:         "Claude Sonnet 5 via Command Code",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			Thinking:            CommandCodeThinkingSupport(),
			SupportedEndpoints:  []string{"/chat/completions"},
		},
	}
}

// GetKiroModels returns the Kiro (AWS CodeWhisperer) model definitions
func GetKiroModels() []*ModelInfo {
	models := []*ModelInfo{
		// --- Base Models ---
		{
			ID:                  "kiro-auto",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Auto",
			Description:         "Automatic model selection by Kiro",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-opus-4-6",
			Object:              "model",
			Created:             1736899200, // 2025-01-15
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 4.6",
			Description:         "Claude Opus 4.6 via Kiro (2.2x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4-6",
			Object:              "model",
			Created:             1739836800, // 2025-02-18
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4.6",
			Description:         "Claude Sonnet 4.6 via Kiro (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-opus-4-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 4.5",
			Description:         "Claude Opus 4.5 via Kiro (2.2x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4.5",
			Description:         "Claude Sonnet 4.5 via Kiro (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4",
			Description:         "Claude Sonnet 4 via Kiro (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-haiku-4-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Haiku 4.5",
			Description:         "Claude Haiku 4.5 via Kiro (0.4x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		// --- Third-party models (via Kiro) ---
		{
			ID:                  "kiro-deepseek-3-2",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro DeepSeek 3.2",
			Description:         "DeepSeek 3.2 via Kiro",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-minimax-m2-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro MiniMax M2.5",
			Description:         "MiniMax M2.5 via Kiro",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-minimax-m2-1",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro MiniMax M2.1",
			Description:         "MiniMax M2.1 via Kiro",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-glm-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GLM-5",
			Description:         "GLM-5 via Kiro",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-qwen3-coder-next",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Qwen3 Coder Next",
			Description:         "Qwen3 Coder Next via Kiro",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		// --- Agentic Variants (Optimized for coding agents with chunked writes) ---
		{
			ID:                  "kiro-claude-sonnet-4-5-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4.5 (Agentic)",
			Description:         "Claude Sonnet 4.5 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4 (Agentic)",
			Description:         "Claude Sonnet 4 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-haiku-4-5-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Haiku 4.5 (Agentic)",
			Description:         "Claude Haiku 4.5 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-deepseek-3-2-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro DeepSeek 3.2 (Agentic)",
			Description:         "DeepSeek 3.2 optimized for coding agents (chunked writes)",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-minimax-m2-5-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro MiniMax M2.5 (Agentic)",
			Description:         "MiniMax M2.5 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-minimax-m2-1-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro MiniMax M2.1 (Agentic)",
			Description:         "MiniMax M2.1 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-glm-5-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GLM-5 (Agentic)",
			Description:         "GLM-5 optimized for coding agents (chunked writes)",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-qwen3-coder-next-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Qwen3 Coder Next (Agentic)",
			Description:         "Qwen3 Coder Next optimized for coding agents (chunked writes)",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
	}
	// Declare /chat/completions support so /v1/responses requests are bridged
	// via the ViaChat mechanism (the kiro executor has no openai-response→kiro
	// translator registered).
	for _, m := range models {
		m.SupportedEndpoints = []string{"/chat/completions"}
	}
	return models
}

// GetAmazonQModels returns the Amazon Q (AWS CodeWhisperer) model definitions.
// These models use the same API as Kiro and share the same executor.
func GetAmazonQModels() []*ModelInfo {
	models := []*ModelInfo{
		{
			ID:                  "amazonq-auto",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro", // Uses Kiro executor - same API
			DisplayName:         "Amazon Q Auto",
			Description:         "Automatic model selection by Amazon Q",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
		{
			ID:                  "amazonq-claude-opus-4.5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Amazon Q Claude Opus 4.5",
			Description:         "Claude Opus 4.5 via Amazon Q (2.2x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
		{
			ID:                  "amazonq-claude-sonnet-4.5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Amazon Q Claude Sonnet 4.5",
			Description:         "Claude Sonnet 4.5 via Amazon Q (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
		{
			ID:                  "amazonq-claude-sonnet-4",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Amazon Q Claude Sonnet 4",
			Description:         "Claude Sonnet 4 via Amazon Q (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
		{
			ID:                  "amazonq-claude-haiku-4.5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Amazon Q Claude Haiku 4.5",
			Description:         "Claude Haiku 4.5 via Amazon Q (0.4x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
	}
	// Declare /chat/completions support so /v1/responses requests are bridged
	// via the ViaChat mechanism (the kiro executor has no openai-response→kiro
	// translator registered).
	for _, m := range models {
		m.SupportedEndpoints = []string{"/chat/completions"}
	}
	return models
}
