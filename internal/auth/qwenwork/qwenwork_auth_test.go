package qwenwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestNewPKCEProducesValidChallenge(t *testing.T) {
	verifier, challenge := NewPKCE()
	if len(verifier) < 43 || len(verifier) > 128 {
		t.Fatalf("verifier length = %d, want 43..128", len(verifier))
	}
	if challenge == "" || challenge == verifier {
		t.Fatalf("challenge = %q, want distinct derived value", challenge)
	}
}

func TestBuildDeviceURLContainsPKCEParamsAndMatchingNonce(t *testing.T) {
	state := &LoginState{Verifier: "v", Challenge: "c", Nonce: "nonce-match-123", MachineID: "machine-1"}
	rawURL, err := BuildDeviceURL(state)
	if err != nil {
		t.Fatalf("BuildDeviceURL returned error: %v", err)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse device URL: %v", err)
	}
	if parsed.Path != "/device/selectAccounts" {
		t.Fatalf("path = %q, want /device/selectAccounts", parsed.Path)
	}
	q := parsed.Query()
	if q.Get("nonce") != "nonce-match-123" {
		t.Fatalf("url nonce = %q, want nonce-match-123", q.Get("nonce"))
	}
	if q.Get("challenge") != "c" || q.Get("challenge_method") != "S256" || q.Get("machine_id") != "machine-1" ||
		q.Get("client_id") != OAuthClientID || q.Get("redirect_uri") != OAuthRedirect {
		t.Fatalf("unexpected query params: %v", q)
	}

	if _, err := BuildDeviceURL(&LoginState{Verifier: "v", Challenge: "c"}); err == nil {
		t.Fatal("expected error when nonce is empty")
	}
}

func TestBuildDeviceURLNonceMatchesPolledNonce(t *testing.T) {
	var polledNonce string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polledNonce = r.URL.Query().Get("nonce")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	state := &LoginState{Verifier: "verifier", Challenge: "challenge", Nonce: NewUUID(), MachineID: "m"}
	rawURL, err := BuildDeviceURL(state)
	if err != nil {
		t.Fatalf("BuildDeviceURL: %v", err)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse URL: %v", err)
	}
	urlNonce := parsed.Query().Get("nonce")

	auth := NewAuth(nil)
	auth.SetOrigin(server.URL)
	if _, err := auth.PollDeviceToken(context.Background(), state, state.Nonce); err != nil {
		t.Fatalf("PollDeviceToken: %v", err)
	}
	if urlNonce == "" || polledNonce != urlNonce {
		t.Fatalf("polled nonce %q != URL nonce %q", polledNonce, urlNonce)
	}
}

func TestPollDeviceTokenPendingAndDone(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("X-QwenWork-Version") == "" {
			t.Fatal("expected X-QwenWork-Version client header")
		}
		if calls == 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":                    "login-token",
			"refresh_token":            "refresh-token",
			"expires_at":               "2027-01-01T00:00:00Z",
			"refresh_token_expires_at": "2027-02-01T00:00:00Z",
		})
	}))
	defer server.Close()

	auth := NewAuth(nil)
	auth.SetOrigin(server.URL)
	state := &LoginState{Verifier: "verifier", Challenge: "challenge", MachineID: "m"}

	pending, err := auth.PollDeviceToken(context.Background(), state, "nonce-1")
	if err != nil {
		t.Fatalf("pending poll returned error: %v", err)
	}
	if pending.Done {
		t.Fatal("404 poll should stay pending")
	}

	done, err := auth.PollDeviceToken(context.Background(), state, "nonce-1")
	if err != nil {
		t.Fatalf("done poll returned error: %v", err)
	}
	if !done.Done || done.Result == nil {
		t.Fatal("200 poll should complete")
	}
	if done.Result.Token != "login-token" || done.Result.RefreshToken != "refresh-token" {
		t.Fatalf("unexpected result: %+v", done.Result)
	}
}

func TestRefreshTokenExchangesCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/deviceToken/refresh" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			RefreshToken string `json:"refresh_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.RefreshToken != "old-refresh" {
			t.Fatalf("refresh_token = %q, want old-refresh", body.RefreshToken)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":         "new-token",
			"refresh_token": "new-refresh",
			"expires_at":    "2027-01-01T00:00:00Z",
		})
	}))
	defer server.Close()

	auth := NewAuth(nil)
	auth.SetOrigin(server.URL)
	result, err := auth.RefreshToken(context.Background(), "old-refresh", "")
	if err != nil {
		t.Fatalf("RefreshToken returned error: %v", err)
	}
	if result.Token != "new-token" || result.RefreshToken != "new-refresh" {
		t.Fatalf("unexpected refresh result: %+v", result)
	}
}

func TestRefreshTokenReturnsStructuredStatusAndUnwrappedContextCancel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("upstream down"))
	}))
	defer server.Close()

	auth := NewAuth(nil)
	auth.SetOrigin(server.URL)
	_, err := auth.RefreshToken(context.Background(), "old-refresh", "")
	var httpErr *HTTPStatusError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTPStatusError 503, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, errCancel := auth.RefreshToken(canceledCtx, "old-refresh", "")
	if !errors.Is(errCancel, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", errCancel)
	}
}

func TestValidateOriginRejectsUnsafeURLs(t *testing.T) {
	if got, err := ValidateOrigin(""); err != nil || got != DefaultOrigin {
		t.Fatalf("ValidateOrigin(\"\") = (%q, %v), want (%q, nil)", got, err, DefaultOrigin)
	}
	if got, err := ValidateOrigin("https://gateway.qwenwork.cn/"); err != nil || got != DefaultOrigin {
		t.Fatalf("ValidateOrigin valid = (%q, %v)", got, err)
	}
	for _, bad := range []string{
		"http://gateway.qwenwork.cn",
		"https://localhost/api",
		"https://127.0.0.1/api",
		"https://10.0.0.1/api",
		"https://169.254.169.254/latest/meta-data",
		"https://100.64.0.1/api",
		"https://[::1]/api",
		"https://[::ffff:127.0.0.1]/api",
		"https://user:pass@gateway.qwenwork.cn",
		"ftp://gateway.qwenwork.cn",
	} {
		if _, err := ValidateOrigin(bad); err == nil {
			t.Errorf("ValidateOrigin(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestTokenStorageRoundTripPreservesManagedFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "qwenwork-abc.json")
	ts := &TokenStorage{
		Token:        "login-token",
		RefreshToken: "refresh-token",
		ExpiresAt:    "2027-01-01T00:00:00Z",
		UID:          "uid-1",
		Origin:       DefaultOrigin,
		UpdatedAt:    "2026-12-15T00:00:00Z",
		Metadata: map[string]any{
			"note":            "keep-me",
			"disabled":        false,
			"excluded_models": []string{"flash"},
		},
	}
	if err := ts.SaveTokenToFile(path); err != nil {
		t.Fatalf("SaveTokenToFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved file: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode saved file: %v", err)
	}
	if doc["type"] != ProviderID || doc["token"] != "login-token" {
		t.Fatalf("saved document missing credential fields: %v", doc)
	}
	if doc["note"] != "keep-me" {
		t.Fatalf("metadata note lost: %v", doc["note"])
	}
	if _, ok := doc["disabled"]; !ok {
		t.Fatal("metadata disabled flag lost")
	}
}

func TestCredentialsFromAuthAcceptsMetadataAndAttributes(t *testing.T) {
	auth := &coreauth.Auth{
		Metadata: map[string]any{"token": "meta-token", "origin": "https://example.invalid"},
	}
	creds := CredentialsFromAuth(auth)
	if creds.Token != "meta-token" || creds.Origin != "https://example.invalid" {
		t.Fatalf("unexpected credentials: %+v", creds)
	}
	attrAuth := &coreauth.Auth{
		Attributes: map[string]string{"token": "attr-token", "auth_kind": "local"},
	}
	creds = CredentialsFromAuth(attrAuth)
	if creds.Token != "attr-token" || creds.AuthKind != "local" || creds.Origin != DefaultOrigin {
		t.Fatalf("unexpected attribute credentials: %+v", creds)
	}
}

func TestBuildAuthRecordUsesStableAccountID(t *testing.T) {
	rec := BuildAuthRecord(&DeviceTokenResult{
		Token:            "login-token",
		RefreshToken:     "refresh-token",
		ExpiresAt:        "2027-01-01T00:00:00Z",
		RefreshExpiresAt: "2027-02-01T00:00:00Z",
	}, UserIdentity{UID: "uid-1", Label: "Tester"}, "machine-1", "")
	if rec == nil {
		t.Fatal("BuildAuthRecord returned nil")
	}
	if rec.Provider != ProviderID {
		t.Fatalf("provider = %q, want %q", rec.Provider, ProviderID)
	}
	if !strings.HasSuffix(rec.FileName, ".json") {
		t.Fatalf("file name = %q, want .json suffix", rec.FileName)
	}
	if rec.ID != AccountID("uid-1", "login-token")+".json" {
		t.Fatalf("unexpected ID: %q", rec.ID)
	}
	if rec.Metadata["token"] != "login-token" || rec.Metadata["refresh_token"] != "refresh-token" {
		t.Fatalf("metadata missing token fields: %v", rec.Metadata)
	}
	if rec.Metadata["refresh_token_expires_at"] != "2027-02-01T00:00:00Z" {
		t.Fatalf("refresh_token_expires_at = %v, want 2027-02-01T00:00:00Z", rec.Metadata["refresh_token_expires_at"])
	}
	storage := StorageFromAuth(rec)
	if storage.RefreshExpiresAt != "2027-02-01T00:00:00Z" {
		t.Fatalf("StorageFromAuth dropped RefreshExpiresAt: got %q", storage.RefreshExpiresAt)
	}
}

func TestSaveTokenToFilePreservesLocalAuthKindAndFreshRefreshExpiry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "qwenwork-local.json")
	ts := &TokenStorage{
		AuthKind:         "local",
		Token:            "fresh-token",
		RefreshExpiresAt: "2028-01-01T00:00:00Z",
		Metadata: map[string]any{
			"auth_kind":                "oauth",
			"refresh_token_expires_at": "2020-01-01T00:00:00Z",
			"refresh_expires_at":       "2019-01-01T00:00:00Z",
			"note":                     "keep",
		},
	}
	if err := ts.SaveTokenToFile(path); err != nil {
		t.Fatalf("SaveTokenToFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved file: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode saved file: %v", err)
	}
	if doc["auth_kind"] != "local" {
		t.Fatalf("auth_kind = %v, want local", doc["auth_kind"])
	}
	if doc["refresh_token_expires_at"] != "2028-01-01T00:00:00Z" {
		t.Fatalf("refresh_token_expires_at = %v, want 2028-01-01T00:00:00Z", doc["refresh_token_expires_at"])
	}
	if _, leaked := doc["refresh_expires_at"]; leaked {
		t.Fatalf("stale refresh_expires_at leaked into saved file: %v", doc)
	}
}
