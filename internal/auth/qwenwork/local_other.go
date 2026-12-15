//go:build !windows

package qwenwork

import "errors"

// LocalAuth is the live login state read from the QwenWork desktop client.
type LocalAuth struct {
	Token        string `json:"token"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    string `json:"expiresAt"`
	Endpoints    struct {
		APIOrigin string `json:"apiOrigin"`
	} `json:"endpoints"`
}

// DefaultAuthDir is empty outside Windows because the desktop client login
// state is only importable there.
func DefaultAuthDir() string { return "" }

// IsLocalAuthSupported reports whether local client login-state import is
// available on this platform.
func IsLocalAuthSupported() bool { return false }

// ReadLocalAuth is only available on Windows.
func ReadLocalAuth(dir string) (*LocalAuth, error) {
	return nil, errors.New("local QwenWork client import is only available on Windows; use OAuth login instead")
}
