// Package qwenwork provides authentication and token management for QwenWork,
// a Qwen desktop workspace whose MaaS endpoint is only reachable with a
// short-lived ticket exchanged from an OAuth device-flow login.
//
// The upstream flow mirrors the CPA qwenwork plugin:
//   - Login: PKCE S256 device flow against gateway.qwenwork.cn
//   - Refresh: POST /api/v1/deviceToken/refresh with the refresh token
//   - Execution: POST /api/desktop-sessions exchanges the login token for a
//     two-hour sk-mm MaaS ticket that authorizes /v1/chat/completions.
package qwenwork

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// ProviderID is the provider key persisted as the auth file "type".
	ProviderID = "qwenwork"
	// DefaultOrigin is the QwenWork gateway origin used for login and ticket exchange.
	DefaultOrigin = "https://gateway.qwenwork.cn"
	// OAuthClientID is the public desktop client id used by the QwenWork client.
	OAuthClientID = "e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb"
	// OAuthRedirect is the custom-scheme redirect used during account selection.
	OAuthRedirect = "qwenwork-cn://"
	// ClientVersion, ReleaseVersion and ClientBuild identify the desktop
	// client build the upstream expects in its X-QwenWork-* headers.
	ClientVersion  = "2.1.0"
	ReleaseVersion = "2.1.0-26111906"
	ClientBuild    = "26111906"
	// RefreshLead refreshes the login token 10 minutes before expiry.
	RefreshLead = 10 * time.Minute
	// DeviceFlowTTL bounds how long a login may stay pending.
	DeviceFlowTTL = 5 * time.Minute
	// AllowCustomAuthDirEnv enables reading local QwenWork desktop credentials
	// from a non-default directory when set to a truthy value ("1", "true", "yes").
	AllowCustomAuthDirEnv = "CLIPROXY_QWENWORK_ALLOW_CUSTOM_AUTH_DIR"
)

// ClientHeaders returns the desktop client identity headers the upstream
// requires for device-flow polling.
func ClientHeaders() map[string]string {
	return map[string]string{
		"X-QwenWork-Version":         ClientVersion,
		"X-QwenWork-Release-Version": ReleaseVersion,
		"X-QwenWork-Build":           ClientBuild,
		"X-QwenWork-Platform":        "win",
		"X-QwenWork-Arch":            "x64",
	}
}

// LoginState holds the PKCE material for one pending device-flow login.
type LoginState struct {
	Verifier  string
	Challenge string
	Nonce     string
	MachineID string
	CreatedAt time.Time
}

// HTTPStatusError represents a non-2xx HTTP response returned by QwenWork.
type HTTPStatusError struct {
	StatusCode int
	Body       string
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	if e.Body != "" {
		return fmt.Sprintf("qwenwork HTTP %d: %s", e.StatusCode, e.Body)
	}
	return fmt.Sprintf("qwenwork HTTP %d", e.StatusCode)
}

// NewPKCE generates a PKCE verifier and its S256 challenge.
func NewPKCE() (verifier, challenge string) {
	var b [48]byte
	_, _ = rand.Read(b[:])
	verifier = base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return
}

// NewUUID generates a random RFC 4122 v4 UUID string.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// Auth drives the QwenWork OAuth device-code flow.
type Auth struct {
	client *http.Client
	origin string
}

// NewAuth creates an Auth instance bound to the configured proxy.
func NewAuth(cfg *config.Config) *Auth {
	httpClient := &http.Client{Timeout: 30 * time.Second}
	if cfg != nil {
		httpClient = util.SetProxy(&cfg.SDKConfig, httpClient)
	}
	return &Auth{client: httpClient, origin: DefaultOrigin}
}

// NewAuthWithClient creates an Auth instance using a caller-supplied HTTP client.
func NewAuthWithClient(client *http.Client) *Auth {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &Auth{client: client, origin: DefaultOrigin}
}

// SetOrigin overrides the gateway origin (primarily for tests).
func (a *Auth) SetOrigin(origin string) {
	if trimmed := strings.TrimSpace(origin); trimmed != "" {
		a.origin = strings.TrimRight(trimmed, "/")
	}
}

// ValidateOrigin enforces the SSRF boundary for caller-supplied QwenWork
// gateway origins: HTTPS only, and never loopback, private, link-local, or
// reserved addresses.
func ValidateOrigin(raw string) (string, error) {
	return ValidateUpstreamURL(raw, DefaultOrigin)
}

// ValidateUpstreamURL enforces HTTPS and rejects loopback, private, link-local,
// and reserved hosts. When raw is empty and fallback is non-empty, fallback is
// returned trimmed of trailing slashes.
func ValidateUpstreamURL(raw, fallback string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if strings.TrimSpace(fallback) != "" {
			return strings.TrimRight(strings.TrimSpace(fallback), "/"), nil
		}
		return "", errors.New("qwenwork: empty upstream url")
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil {
		return "", fmt.Errorf("qwenwork: invalid url: %w", errParse)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", fmt.Errorf("qwenwork: url scheme must be https: %q", parsed.Scheme)
	}
	if parsed.User != nil {
		return "", errors.New("qwenwork: url userinfo is not allowed")
	}
	host := parsed.Hostname()
	if host == "" {
		return "", errors.New("qwenwork: url missing host")
	}
	if validateHost(host) {
		return "", fmt.Errorf("qwenwork: url host is not allowed: %q", host)
	}
	return strings.TrimRight(trimmed, "/"), nil
}

// validateHost is a package-level seam so tests can verify host checks without
// weakening production validation.
var validateHost = isForbiddenHost

func isForbiddenHost(host string) bool {
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if normalized == "" || normalized == "localhost" || strings.HasSuffix(normalized, ".localhost") ||
		strings.HasSuffix(normalized, ".local") || strings.HasSuffix(normalized, ".internal") {
		return true
	}
	addr, errAddr := netip.ParseAddr(normalized)
	if errAddr != nil {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() {
		return true
	}
	if addr.Is4() {
		octets := addr.As4()
		// 100.64.0.0/10 carrier-grade NAT and 0.0.0.0/8 / broadcast are reserved.
		if octets[0] == 100 && octets[1] >= 64 && octets[1] <= 127 {
			return true
		}
		if octets[0] == 0 || octets[0] == 255 {
			return true
		}
	}
	return false
}

func isCustomAuthDirAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(AllowCustomAuthDirEnv))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// BuildDeviceURL builds the account-selection authorization URL using the
// PKCE challenge and nonce stored in state.
func BuildDeviceURL(state *LoginState) (string, error) {
	if state == nil {
		return "", errors.New("qwenwork login: state is required")
	}
	challenge := strings.TrimSpace(state.Challenge)
	if challenge == "" {
		return "", errors.New("qwenwork login: missing PKCE challenge")
	}
	nonce := strings.TrimSpace(state.Nonce)
	if nonce == "" {
		return "", errors.New("qwenwork login: missing nonce")
	}
	q := url.Values{}
	q.Set("challenge", challenge)
	q.Set("challenge_method", "S256")
	q.Set("nonce", nonce)
	q.Set("machine_id", strings.TrimSpace(state.MachineID))
	q.Set("client_id", OAuthClientID)
	q.Set("redirect_uri", OAuthRedirect)
	return DefaultOrigin + "/device/selectAccounts?" + q.Encode(), nil
}

// DeviceTokenResult is the payload returned once the user approves the login.
type DeviceTokenResult struct {
	Token            string
	RefreshToken     string
	ExpiresAt        string
	RefreshExpiresAt string
}

// PollResult is one device-token poll outcome.
type PollResult struct {
	Done   bool
	Result *DeviceTokenResult
}

// PollDeviceToken checks the device-token endpoint once.
//
// Upstream answers 404 while the user has not finished logging in; 200 carries
// the login token and refresh token.
func (a *Auth) PollDeviceToken(ctx context.Context, state *LoginState, nonce string) (*PollResult, error) {
	if state == nil || strings.TrimSpace(state.Verifier) == "" {
		return nil, errors.New("qwenwork login: missing PKCE verifier")
	}
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		nonce = strings.TrimSpace(state.Nonce)
	}
	if nonce == "" {
		return nil, errors.New("qwenwork login: missing nonce")
	}
	q := url.Values{}
	q.Set("nonce", nonce)
	q.Set("verifier", state.Verifier)
	q.Set("challenge_method", "S256")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.origin+"/api/v1/deviceToken/poll?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("x-request-id", NewUUID())
	req.Header.Set("user-agent", "QwenWork/"+ClientVersion)
	for k, v := range ClientHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("qwenwork login: close poll response: %v", errClose)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return &PollResult{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qwenwork login: poll failed HTTP %d: %s", resp.StatusCode, truncate(string(body), 160))
	}
	var out struct {
		Token            string `json:"token"`
		DeviceToken      string `json:"device_token"`
		RefreshToken     string `json:"refresh_token"`
		ExpiresAt        string `json:"expires_at"`
		RefreshExpiresAt string `json:"refresh_token_expires_at"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("qwenwork login: parse poll response: %w", err)
	}
	token := firstNonEmpty(out.Token, out.DeviceToken)
	if token == "" {
		return &PollResult{}, nil
	}
	if out.RefreshToken == "" {
		return nil, fmt.Errorf("qwenwork login: poll response missing refresh_token")
	}
	return &PollResult{
		Done: true,
		Result: &DeviceTokenResult{
			Token:            token,
			RefreshToken:     out.RefreshToken,
			ExpiresAt:        out.ExpiresAt,
			RefreshExpiresAt: out.RefreshExpiresAt,
		},
	}, nil
}

// UserIdentity is the account identity fetched from account-context.
type UserIdentity struct {
	UID   string
	Label string
}

// FetchUserIdentity resolves the account uid and display name for a login token.
func FetchUserIdentity(ctx context.Context, client *http.Client, origin, token string) UserIdentity {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	origin = strings.TrimRight(firstNonEmpty(origin, DefaultOrigin), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/v1/adapter/user/account-context?include=user,plan,quota", nil)
	if err != nil {
		return UserIdentity{}
	}
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return UserIdentity{}
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("qwenwork login: close identity response: %v", errClose)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return UserIdentity{}
	}
	var out struct {
		Data struct {
			User struct {
				ID       string `json:"id"`
				Name     string `json:"name"`
				Username string `json:"username"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return UserIdentity{}
	}
	return UserIdentity{
		UID:   strings.TrimSpace(out.Data.User.ID),
		Label: firstNonEmpty(out.Data.User.Name, out.Data.User.Username),
	}
}

// RefreshToken exchanges a refresh token for a fresh login token.
func (a *Auth) RefreshToken(ctx context.Context, refreshToken, origin string) (*DeviceTokenResult, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, fmt.Errorf("qwenwork refresh: missing refresh token")
	}
	if strings.TrimSpace(origin) != "" {
		validated, errOrigin := ValidateOrigin(origin)
		if errOrigin != nil {
			return nil, errOrigin
		}
		origin = validated
	} else {
		origin = strings.TrimRight(firstNonEmpty(a.origin, DefaultOrigin), "/")
	}
	body, err := json.Marshal(map[string]any{
		"refresh_token": refreshToken,
		"client_id":     OAuthClientID,
		"redirect_uri":  OAuthRedirect,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/v1/deviceToken/refresh", strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("qwenwork refresh: close response: %v", errClose)
		}
	}()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode, Body: truncate(string(respBody), 200)}
	}
	var out struct {
		Token            string `json:"token"`
		DeviceToken      string `json:"device_token"`
		RefreshToken     string `json:"refresh_token"`
		ExpiresAt        string `json:"expires_at"`
		RefreshExpiresAt string `json:"refresh_token_expires_at"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("qwenwork refresh: parse response: %w", err)
	}
	token := firstNonEmpty(out.Token, out.DeviceToken)
	if token == "" {
		return nil, fmt.Errorf("qwenwork refresh: response missing token")
	}
	return &DeviceTokenResult{
		Token:            token,
		RefreshToken:     out.RefreshToken,
		ExpiresAt:        out.ExpiresAt,
		RefreshExpiresAt: out.RefreshExpiresAt,
	}, nil
}

// Credentials is the credential set an executor or quota lookup reads from an
// auth record. Hand-written auth files may use metadata or attribute keys.
type Credentials struct {
	Token        string
	RefreshToken string
	Origin       string
	MachineID    string
	AuthKind     string
	AuthDir      string
}

// CredentialsFromAuth extracts QwenWork credentials from an auth record.
func CredentialsFromAuth(auth *coreauth.Auth) Credentials {
	if auth == nil {
		return Credentials{}
	}
	creds := Credentials{
		Token:        metadataString(auth, "token", "access_token", "accessToken"),
		RefreshToken: metadataString(auth, "refresh_token", "refreshToken"),
		Origin:       metadataString(auth, "origin", "base_url"),
		MachineID:    metadataString(auth, "machine_id"),
		AuthKind:     metadataString(auth, "auth_kind"),
		AuthDir:      metadataString(auth, "auth_dir"),
	}
	if creds.Token == "" && auth.Attributes != nil {
		for _, key := range []string{"token", "access_token", "api_key"} {
			if v := strings.TrimSpace(auth.Attributes[key]); v != "" {
				creds.Token = v
				break
			}
		}
	}
	if creds.Origin == "" && auth.Attributes != nil {
		creds.Origin = strings.TrimSpace(auth.Attributes["origin"])
	}
	if creds.Origin == "" && auth.Attributes != nil {
		creds.Origin = strings.TrimSpace(auth.Attributes["base_url"])
	}
	if creds.RefreshToken == "" && auth.Attributes != nil {
		creds.RefreshToken = strings.TrimSpace(auth.Attributes["refresh_token"])
	}
	if creds.AuthKind == "" && auth.Attributes != nil {
		creds.AuthKind = strings.TrimSpace(auth.Attributes["auth_kind"])
	}
	if strings.TrimSpace(creds.Origin) == "" {
		creds.Origin = DefaultOrigin
	}
	return creds
}

// TokenSuffix returns a short stable suffix derived from a token, used when
// the account uid cannot be resolved.
func TokenSuffix(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:4])
}

// ShortHash returns the first 4 bytes of the SHA-256 of value as hex.
func ShortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:4])
}

// AccountID builds the credential file ID for an account.
func AccountID(uid, token string) string {
	if strings.TrimSpace(uid) != "" {
		return ProviderID + "-" + ShortHash(uid)
	}
	return ProviderID + "-" + TokenSuffix(token)
}

// CredentialFileName returns the .json file name used to persist credentials.
// The result always ends in .json so the auth store and management UI list it.
func CredentialFileName(uid, token string) string {
	return AccountID(uid, token) + ".json"
}

// BuildAuthRecord assembles the persisted auth record for a successful login.
func BuildAuthRecord(result *DeviceTokenResult, identity UserIdentity, machineID string, origin string) *coreauth.Auth {
	if result == nil || strings.TrimSpace(result.Token) == "" {
		return nil
	}
	token := strings.TrimSpace(result.Token)
	uid := strings.TrimSpace(identity.UID)
	label := strings.TrimSpace(identity.Label)
	if label == "" {
		label = "QwenWork"
	}
	origin = strings.TrimRight(firstNonEmpty(origin, DefaultOrigin), "/")
	now := time.Now().Format(time.RFC3339)
	metadata := map[string]any{
		"type":               ProviderID,
		"provider":           ProviderID,
		"oauth_provider":     ProviderID,
		"auth_kind":          "oauth",
		"auth_method":        "oauth",
		"token":              token,
		"refresh_token":      strings.TrimSpace(result.RefreshToken),
		"expires_at":               result.ExpiresAt,
		"refresh_token_expires_at": result.RefreshExpiresAt,
		"machine_id":         machineID,
		"uid":                uid,
		"label":              label,
		"name":               "千问办公 OAuth（" + label + "）",
		"display_name":       label,
		"key_source":         "oauth",
		"origin":             origin,
		"updated_at":         now,
	}
	accountID := AccountID(uid, token)
	fileName := accountID + ".json"
	return &coreauth.Auth{
		ID:       fileName,
		Provider: ProviderID,
		FileName: fileName,
		Label:    label,
		Metadata: metadata,
		Attributes: map[string]string{
			"auth_kind": "oauth",
		},
	}
}

// RefreshLeadForAuth returns the proactive refresh lead for a credential.
func RefreshLeadForAuth() *time.Duration {
	lead := RefreshLead
	return &lead
}

// NextRefreshAfter returns the next proactive refresh time derived from an
// RFC3339 expiry. Missing or past-day values fall back to a 50-minute window.
func NextRefreshAfter(expiresAt string) time.Time {
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(expiresAt)); err == nil {
		if next := t.Add(-RefreshLead); next.After(time.Now()) {
			return next
		}
	}
	return time.Now().Add(50 * time.Minute)
}

func metadataString(auth *coreauth.Auth, keys ...string) string {
	if auth == nil {
		return ""
	}
	for _, key := range keys {
		if auth.Metadata == nil {
			break
		}
		if value, ok := auth.Metadata[key].(string); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
