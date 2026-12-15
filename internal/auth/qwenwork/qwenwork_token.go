package qwenwork

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// TokenStorage stores the login token, refresh token and account metadata
// persisted as a QwenWork auth file.
type TokenStorage struct {
	Type             string `json:"type"`
	Provider         string `json:"provider,omitempty"`
	OAuthProvider    string `json:"oauth_provider,omitempty"`
	AuthKind         string `json:"auth_kind,omitempty"`
	Token            string `json:"token"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	ExpiresAt        string `json:"expires_at,omitempty"`
	RefreshExpiresAt string `json:"refresh_token_expires_at,omitempty"`
	MachineID        string `json:"machine_id,omitempty"`
	UID              string `json:"uid,omitempty"`
	Label            string `json:"label,omitempty"`
	Name             string `json:"name,omitempty"`
	DisplayName      string `json:"display_name,omitempty"`
	KeySource        string `json:"key_source,omitempty"`
	Origin           string `json:"origin,omitempty"`
	UpdatedAt        string `json:"updated_at,omitempty"`

	Metadata map[string]any `json:"-"`
}

// SetMetadata allows the token store to merge status fields before saving.
func (ts *TokenStorage) SetMetadata(meta map[string]any) {
	ts.Metadata = meta
}

// qwenworkCredentialFields are the storage-owned credential fields; metadata
// copies of these keys must never overwrite fresher storage values.
var qwenworkCredentialFields = map[string]struct{}{
	"type":               {},
	"provider":           {},
	"oauth_provider":     {},
	"auth_kind":          {},
	"token":              {},
	"refresh_token":      {},
	"expires_at":               {},
	"refresh_expires_at":       {},
	"refresh_token_expires_at": {},
	"machine_id":         {},
	"uid":                {},
	"label":              {},
	"name":               {},
	"display_name":       {},
	"key_source":         {},
	"origin":             {},
	"updated_at":         {},
}

// SaveTokenToFile writes the credential to a JSON auth file.
func (ts *TokenStorage) SaveTokenToFile(authFilePath string) error {
	misc.LogSavingCredentials(authFilePath)
	ts.Type = ProviderID
	if strings.TrimSpace(ts.AuthKind) == "" {
		ts.AuthKind = "oauth"
	}
	if ts.Provider == "" {
		ts.Provider = ProviderID
	}
	if ts.OAuthProvider == "" {
		ts.OAuthProvider = ProviderID
	}
	if err := os.MkdirAll(filepath.Dir(authFilePath), 0700); err != nil {
		return fmt.Errorf("qwenwork token storage: create directory: %w", err)
	}

	data := map[string]any{
		"type":       ts.Type,
		"provider":   ts.Provider,
		"auth_kind":  ts.AuthKind,
		"token":      ts.Token,
		"updated_at": ts.UpdatedAt,
	}
	if ts.OAuthProvider != "" {
		data["oauth_provider"] = ts.OAuthProvider
	}
	if ts.RefreshToken != "" {
		data["refresh_token"] = ts.RefreshToken
	}
	if ts.ExpiresAt != "" {
		data["expires_at"] = ts.ExpiresAt
	}
	if ts.RefreshExpiresAt != "" {
		data["refresh_token_expires_at"] = ts.RefreshExpiresAt
	}
	if ts.MachineID != "" {
		data["machine_id"] = ts.MachineID
	}
	if ts.UID != "" {
		data["uid"] = ts.UID
	}
	if ts.Label != "" {
		data["label"] = ts.Label
	}
	if ts.Name != "" {
		data["name"] = ts.Name
	}
	if ts.DisplayName != "" {
		data["display_name"] = ts.DisplayName
	}
	if ts.KeySource != "" {
		data["key_source"] = ts.KeySource
	}
	if ts.Origin != "" {
		data["origin"] = ts.Origin
	}

	// Managed saves supply the current metadata, including deliberate deletions.
	// Only login callers without a metadata snapshot inherit settings from disk.
	metadata := ts.Metadata
	if metadata == nil {
		if raw, errRead := os.ReadFile(authFilePath); errRead == nil {
			_ = json.Unmarshal(raw, &metadata)
		}
	}
	for k, v := range metadata {
		if _, isCred := qwenworkCredentialFields[k]; isCred {
			continue
		}
		if _, exists := data[k]; !exists || ts.Metadata != nil {
			data[k] = v
		}
	}

	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("qwenwork token storage: encode token file: %w", err)
	}
	file, err := os.CreateTemp(filepath.Dir(authFilePath), ".qwenwork-token-*")
	if err != nil {
		return fmt.Errorf("qwenwork token storage: create token file: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, errWrite := file.Write(append(raw, '\n')); errWrite != nil {
		_ = file.Close()
		return fmt.Errorf("qwenwork token storage: write token file: %w", errWrite)
	}
	if errClose := file.Close(); errClose != nil {
		return fmt.Errorf("qwenwork token storage: close token file: %w", errClose)
	}
	if errRename := os.Rename(file.Name(), authFilePath); errRename != nil {
		return fmt.Errorf("qwenwork token storage: replace token file: %w", errRename)
	}
	return nil
}

// StorageFromAuth converts an auth record back into TokenStorage so refresh
// results can be persisted through the shared FileTokenStore.
func StorageFromAuth(auth *coreauth.Auth) *TokenStorage {
	if auth == nil {
		return nil
	}
	creds := CredentialsFromAuth(auth)
	ts := &TokenStorage{
		Type:             ProviderID,
		Provider:         ProviderID,
		OAuthProvider:    ProviderID,
		AuthKind:         firstNonEmpty(creds.AuthKind, "oauth"),
		Token:            creds.Token,
		RefreshToken:     creds.RefreshToken,
		MachineID:        creds.MachineID,
		Origin:           creds.Origin,
		UID:              metadataString(auth, "uid"),
		Label:            metadataString(auth, "label"),
		Name:             metadataString(auth, "name"),
		DisplayName:      metadataString(auth, "display_name"),
		ExpiresAt:        metadataString(auth, "expires_at", "expiresAt"),
		RefreshExpiresAt: metadataString(auth, "refresh_token_expires_at", "refresh_expires_at"),
		KeySource:        metadataString(auth, "key_source"),
		UpdatedAt:        metadataString(auth, "updated_at"),
	}
	return ts
}
