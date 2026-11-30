package helps

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// AntigravityFingerprintPlatform resolves the User-Agent platform fragment for
// a credential from its fingerprint profile: the credential's own
// "fingerprint_profile" override (validated; an unrecognized value falls back)
// or the provider-wide antigravity.fingerprint-profile default, seeded by the
// stable credential ID. Every outbound Antigravity path for a credential should
// use this so the credential never presents two platforms. Empty means "use
// the built-in default platform".
func AntigravityFingerprintPlatform(cfg *config.Config, auth *cliproxyauth.Auth) string {
	global := ""
	if cfg != nil {
		global = cfg.Antigravity.FingerprintProfile
	}
	seed := ""
	if auth != nil {
		seed = auth.ID
	}
	return config.ResolveAntigravityCredentialFingerprintPlatform(CredentialFingerprintProfileRaw(auth), global, seed)
}

// CredentialFingerprintProfileRaw returns the credential's own
// "fingerprint_profile" override (attribute first, then metadata), unvalidated.
// It is the single lookup used by every Antigravity path (generation and model
// probing alike) so all callers resolve the same platform for a credential.
func CredentialFingerprintProfileRaw(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["fingerprint_profile"]); v != "" {
			return v
		}
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["fingerprint_profile"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
