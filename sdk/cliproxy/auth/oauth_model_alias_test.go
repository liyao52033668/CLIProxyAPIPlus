package auth

import (
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestResolveOAuthUpstreamModel_SuffixPreservation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		aliases map[string][]internalconfig.OAuthModelAlias
		channel string
		input   string
		want    string
	}{
		{
			name: "numeric suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "gemini-cli",
			input:   "gemini-2.5-pro(8192)",
			want:    "gemini-2.5-pro-exp-03-25(8192)",
		},
		{
			name: "level suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"claude": {{Name: "claude-sonnet-4-5-20250514", Alias: "claude-sonnet-4-5"}},
			},
			channel: "claude",
			input:   "claude-sonnet-4-5(high)",
			want:    "claude-sonnet-4-5-20250514(high)",
		},
		{
			name: "no suffix unchanged",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "gemini-cli",
			input:   "gemini-2.5-pro",
			want:    "gemini-2.5-pro-exp-03-25",
		},
		{
			name: "kiro alias resolves",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"kiro": {{Name: "kiro-claude-sonnet-4-5", Alias: "sonnet"}},
			},
			channel: "kiro",
			input:   "sonnet",
			want:    "kiro-claude-sonnet-4-5",
		},
		{
			name: "config suffix takes priority",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"claude": {{Name: "claude-sonnet-4-5-20250514(low)", Alias: "claude-sonnet-4-5"}},
			},
			channel: "claude",
			input:   "claude-sonnet-4-5(high)",
			want:    "claude-sonnet-4-5-20250514(low)",
		},
		{
			name: "auto suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "gemini-cli",
			input:   "gemini-2.5-pro(auto)",
			want:    "gemini-2.5-pro-exp-03-25(auto)",
		},
		{
			name: "none suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "gemini-cli",
			input:   "gemini-2.5-pro(none)",
			want:    "gemini-2.5-pro-exp-03-25(none)",
		},
		{
			name: "github-copilot suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"github-copilot": {{Name: "claude-opus-4.6", Alias: "opus"}},
			},
			channel: "github-copilot",
			input:   "opus(medium)",
			want:    "claude-opus-4.6(medium)",
		},
		{
			name: "github-copilot no suffix",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"github-copilot": {{Name: "claude-opus-4.6", Alias: "opus"}},
			},
			channel: "github-copilot",
			input:   "opus",
			want:    "claude-opus-4.6",
		},
		{
			name: "github-copilot virtual auto bypasses legacy alias",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"github-copilot": {{Name: "auto", Alias: "gh-auto"}},
			},
			channel: "github-copilot",
			input:   "gh-auto",
			want:    "",
		},
		{
			name: "kimi suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"kimi": {{Name: "kimi-k2.5", Alias: "k2.5"}},
			},
			channel: "kimi",
			input:   "k2.5(high)",
			want:    "kimi-k2.5(high)",
		},
		{
			name: "case insensitive alias lookup with suffix",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "Gemini-2.5-Pro"}},
			},
			channel: "gemini-cli",
			input:   "gemini-2.5-pro(high)",
			want:    "gemini-2.5-pro-exp-03-25(high)",
		},
		{
			name: "no alias returns empty",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "gemini-cli",
			input:   "unknown-model(high)",
			want:    "",
		},
		{
			name: "wrong channel returns empty",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "claude",
			input:   "gemini-2.5-pro(high)",
			want:    "",
		},
		{
			name: "empty suffix filtered out",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "gemini-cli",
			input:   "gemini-2.5-pro()",
			want:    "gemini-2.5-pro-exp-03-25",
		},
		{
			name: "incomplete suffix treated as no suffix",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro(high"}},
			},
			channel: "gemini-cli",
			input:   "gemini-2.5-pro(high",
			want:    "gemini-2.5-pro-exp-03-25",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mgr := NewManager(nil, nil, nil)
			mgr.SetConfig(&internalconfig.Config{})
			mgr.SetOAuthModelAlias(tt.aliases)

			auth := createAuthForChannel(tt.channel)
			got := mgr.resolveOAuthUpstreamModel(auth, tt.input)
			if got != tt.want {
				t.Errorf("resolveOAuthUpstreamModel(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func createAuthForChannel(channel string) *Auth {
	switch channel {
	case "gemini-cli":
		return &Auth{Provider: "gemini-cli"}
	case "claude":
		return &Auth{Provider: "claude", Attributes: map[string]string{"auth_kind": "oauth"}}
	case "vertex":
		return &Auth{Provider: "vertex", Attributes: map[string]string{"auth_kind": "oauth"}}
	case "codex":
		return &Auth{Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}}
	case "aistudio":
		return &Auth{Provider: "aistudio"}
	case "antigravity":
		return &Auth{Provider: "antigravity"}
	case "kimi":
		return &Auth{Provider: "kimi"}
	case "kiro":
		return &Auth{Provider: "kiro"}
	case "github-copilot":
		return &Auth{Provider: "github-copilot"}
	default:
		return &Auth{Provider: channel}
	}
}

func TestOAuthModelAliasChannel_Kimi(t *testing.T) {
	t.Parallel()

	for _, provider := range []string{"kimi", "kimi-ai", "kimi.ai", "kimi.com"} {
		if got := OAuthModelAliasChannel(provider, "oauth"); got != provider {
			t.Fatalf("OAuthModelAliasChannel(%q) = %q, want %q", provider, got, provider)
		}
	}
}

func TestOAuthModelAliasChannel_GitHubCopilot(t *testing.T) {
	t.Parallel()

	if got := OAuthModelAliasChannel("github-copilot", ""); got != "github-copilot" {
		t.Fatalf("OAuthModelAliasChannel() = %q, want %q", got, "github-copilot")
	}
}

func TestOAuthModelAliasChannel_Kiro(t *testing.T) {
	t.Parallel()

	if got := OAuthModelAliasChannel("kiro", ""); got != "kiro" {
		t.Fatalf("OAuthModelAliasChannel() = %q, want %q", got, "kiro")
	}
}

func TestOAuthModelAliasChannel_XAI(t *testing.T) {
	t.Parallel()

	if got := OAuthModelAliasChannel("xai", "oauth"); got != "xai" {
		t.Fatalf("OAuthModelAliasChannel() = %q, want %q", got, "xai")
	}
}

func TestApplyOAuthModelAlias_XAI(t *testing.T) {
	t.Parallel()

	aliases := map[string][]internalconfig.OAuthModelAlias{
		"xai": {{Name: "grok-4.3", Alias: "grok-latest"}},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(aliases)

	auth := &Auth{ID: "xai-auth", Provider: "xai"}
	resolved := mgr.applyOAuthModelAlias(auth, "grok-latest")
	if resolved != "grok-4.3" {
		t.Fatalf("applyOAuthModelAlias() = %q, want %q", resolved, "grok-4.3")
	}
}

// Every ported provider that owns an auth file type must also be listed in
// OAuthModelAliasChannel, otherwise its oauth-model-alias entries are silently
// dropped (registerModelAliases and request routing both key off the channel).
func TestOAuthModelAliasChannel_PortedProviders(t *testing.T) {
	t.Parallel()

	for _, provider := range []string{"lobsterai", "devin", "freebuff", "xai", "commandcode", "alysis", "qwenwork"} {
		if got := OAuthModelAliasChannel(provider, "oauth"); got != provider {
			t.Errorf("OAuthModelAliasChannel(%q, oauth) = %q, want %q", provider, got, provider)
		}
	}
}

func TestApplyOAuthModelAlias_PortedProviders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		provider string
		name     string
		alias    string
	}{
		{provider: "lobsterai", name: "deepseek-v4-pro", alias: "ds-pro"},
		{provider: "devin", name: "swe-1-7", alias: "devin-swe"},
		{provider: "freebuff", name: "claude-sonnet-4-5", alias: "fb-sonnet"},
		{provider: "alysis", name: "deepseek-v4-flash", alias: "ds-flash"},
		{provider: "qwenwork", name: "glm-5.4", alias: "qw-glm"},
	}

	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			t.Parallel()

			mgr := NewManager(nil, nil, nil)
			mgr.SetConfig(&internalconfig.Config{})
			mgr.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
				tt.provider: {{Name: tt.name, Alias: tt.alias}},
			})

			auth := &Auth{ID: tt.provider + "-auth", Provider: tt.provider, Attributes: map[string]string{"auth_kind": "oauth"}}
			resolved := mgr.applyOAuthModelAlias(auth, tt.alias)
			if resolved != tt.name {
				t.Fatalf("applyOAuthModelAlias(%q) = %q, want %q", tt.alias, resolved, tt.name)
			}
		})
	}
}

func TestApplyOAuthModelAlias_SuffixPreservation(t *testing.T) {
	t.Parallel()

	aliases := map[string][]internalconfig.OAuthModelAlias{
		"gemini-cli": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(aliases)

	auth := &Auth{ID: "test-auth-id", Provider: "gemini-cli"}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "gemini-2.5-pro(8192)")
	if resolvedModel != "gemini-2.5-pro-exp-03-25(8192)" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "gemini-2.5-pro-exp-03-25(8192)")
	}
}
