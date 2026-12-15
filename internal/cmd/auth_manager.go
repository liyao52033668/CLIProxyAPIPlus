package cmd

import (
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v7/sdk/auth"
)

// newAuthManager creates a new authentication manager instance with all supported
// authenticators and a file-based token store.
//
// Returns:
//   - *sdkAuth.Manager: A configured authentication manager instance
func newAuthManager() *sdkAuth.Manager {
	store := sdkAuth.GetTokenStore()
	manager := sdkAuth.NewManager(store,
		sdkAuth.NewGeminiAuthenticator(),
		sdkAuth.NewCodexAuthenticator(),
		sdkAuth.NewClaudeAuthenticator(),
		sdkAuth.NewAntigravityAuthenticator(),
		sdkAuth.NewKimiAuthenticator(),
		sdkAuth.NewKimiAIAuthenticator(),
		sdkAuth.NewKimiAIDotAuthenticator(),
		sdkAuth.NewKiroAuthenticator(),
		sdkAuth.NewGitHubCopilotAuthenticator(),
		sdkAuth.NewKiloAuthenticator(),
		sdkAuth.NewGitLabAuthenticator(),
		sdkAuth.NewCodeBuddyAuthenticator(),
		sdkAuth.NewCodeBuddyAIAuthenticator(),
		sdkAuth.NewCursorAuthenticator(),
		sdkAuth.NewQoderAuthenticator(),
		sdkAuth.NewCodeArtsAuthenticator(),
		sdkAuth.NewJoyCodeAuthenticator(),
		sdkAuth.NewXAIAuthenticator(),
		sdkAuth.NewCommandCodeAuthenticator(),
		sdkAuth.NewDevinAuthenticator(),
		sdkAuth.NewLobsterAIAuthenticator(),
		sdkAuth.NewAlysisAuthenticator(),
		sdkAuth.NewMetaAuthenticator(),
		sdkAuth.NewQwenworkAuthenticator(),
	)
	return manager
}
