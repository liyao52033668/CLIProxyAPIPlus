// Package registry provides model definitions for various AI service providers.
package registry

import "strings"

// qwenworkModelDefs describes the 14 QwenWork models.
var qwenworkModelDefs = []struct {
	ID        string
	Name      string
	Desc      string
	Vision    bool
	Reasoning bool
}{
	{"flash", "标准", "极速全能，秒杀日常任务", true, true},
	{"pro", "高级", "性能均衡，擅长复杂任务", false, true},
	{"qwen4-max", "Qwen4-Max", "强大出众，适合大型任务", true, true},
	{"qwen3.8-max-preview", "Qwen3.8-Max", "全维旗舰，驾驭高难任务", true, true},
	{"qwen3.8-flash", "Qwen3.8-Flash", "轻量高效，适合高频任务", true, true},
	{"minimax-m3.1-flash", "MiniMax-M3.1-Flash", "多模态，擅长办公、Agent 与编程", true, true},
	{"glm-5.4", "GLM-5.4", "擅长编程，适合多步骤和视觉任务", false, true},
	{"ling-3.1-flash", "Ling-3.1-Flash", "长程推理，擅长办公与编程", false, true},
	{"deepseek-flash", "DeepSeek-V4.1-Flash", "视觉推理，擅长编程与智能体任务", true, true},
	{"deepseek-v4-pro", "Deepseek-V4-Pro", "深度推理，擅长数理与编程", false, true},
	{"glm-5.3", "GLM-5.3", "百万上下文，擅长工程与 Agent", false, true},
	{"glm-5.3-flash", "GLM-5.3-Flash", "轻量多模态，擅长视觉编程", true, true},
	{"kimi-k3.1-pro", "Kimi-K3.1-Pro", "长上下文，擅长前端与深研", true, true},
	{"step-5-preview", "Step-5-Preview", "多模态，擅长 CLI、深研与编程", true, true},
}

var qwenworkReasoningLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// GetQwenworkModels returns the QwenWork model catalog as model metadata used
// for model listing, routing, and alias configuration. The upstream exposes
// the same OpenAI-compatible chat completions surface for every model and
// selects reasoning through reasoning_effort.
func GetQwenworkModels() []*ModelInfo {
	out := make([]*ModelInfo, 0, len(qwenworkModelDefs))
	for _, def := range qwenworkModelDefs {
		modalities := []string{"text"}
		if def.Vision {
			modalities = append(modalities, "image")
		}
		info := &ModelInfo{
			ID:                        def.ID,
			Object:                    "model",
			Created:                   1767225600,
			OwnedBy:                   "qwenwork",
			Type:                      "qwenwork",
			DisplayName:               def.Name,
			Name:                      def.ID,
			Description:               def.Desc,
			ContextLength:             1000000,
			MaxCompletionTokens:       32768,
			SupportedEndpoints:        []string{"/chat/completions"},
			SupportedInputModalities:  modalities,
			SupportedOutputModalities: []string{"text"},
		}
		if def.Reasoning {
			info.Thinking = &ThinkingSupport{Levels: append([]string(nil), qwenworkReasoningLevels...)}
		}
		out = append(out, info)
	}
	return out
}

// IsKnownQwenworkModel reports whether id (optionally prefixed with
// "qwenwork/") is one of the known QwenWork model IDs.
func IsKnownQwenworkModel(id string) bool {
	clean := CleanQwenworkModelName(id)
	for _, def := range qwenworkModelDefs {
		if def.ID == clean {
			return true
		}
	}
	return false
}

// CleanQwenworkModelName strips a leading "qwenwork/" provider prefix
// case-insensitively.
func CleanQwenworkModelName(id string) string {
	const prefix = "qwenwork/"
	if len(id) > len(prefix) && strings.EqualFold(id[:len(prefix)], prefix) {
		return id[len(prefix):]
	}
	return id
}
