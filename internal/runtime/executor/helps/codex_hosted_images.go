package helps

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
)

// CodexModelSkipsAutoImageGeneration reports whether automatic hosted
// image_generation tool injection must be skipped for model. Meta Muse models
// (e.g. muse-ember-1.1-free, muse-spark-1.2, meta/muse-*) do not support
// OpenAI Codex's hosted image_generation tool.
func CodexModelSkipsAutoImageGeneration(model string) bool {
	modelName := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if modelName == "" {
		return false
	}
	return signature.SignatureProviderFromModelName(modelName) == signature.SignatureProviderMeta
}
