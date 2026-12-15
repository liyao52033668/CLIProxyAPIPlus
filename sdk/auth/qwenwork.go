package auth

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qwenwork"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// QwenworkAuthenticator implements the QwenWork OAuth device-code login with PKCE.
type QwenworkAuthenticator struct{}

// NewQwenworkAuthenticator constructs a new QwenWork authenticator.
func NewQwenworkAuthenticator() *QwenworkAuthenticator {
	return &QwenworkAuthenticator{}
}

// Provider returns the provider key for QwenWork.
func (QwenworkAuthenticator) Provider() string { return qwenwork.ProviderID }

// RefreshLead refreshes the login token before it expires.
func (QwenworkAuthenticator) RefreshLead() *time.Duration {
	return qwenwork.RefreshLeadForAuth()
}

// Login runs the QwenWork device-code login, waits for approval, resolves the
// account identity, and returns the auth record to persist.
func (a QwenworkAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts == nil {
		opts = &LoginOptions{}
	}

	verifier, challenge := qwenwork.NewPKCE()
	nonce := qwenwork.NewUUID()
	machineID := qwenwork.NewUUID()
	state := &qwenwork.LoginState{
		Verifier:  verifier,
		Challenge: challenge,
		Nonce:     nonce,
		MachineID: machineID,
		CreatedAt: time.Now(),
	}

	authURL, err := qwenwork.BuildDeviceURL(state)
	if err != nil {
		return nil, err
	}
	fmt.Printf("Open the following URL to sign in to QwenWork:\n%s\n\n", authURL)
	if !opts.NoBrowser && browser.IsAvailable() {
		if errOpen := browser.OpenURL(authURL); errOpen != nil {
			log.Warnf("Failed to open browser automatically: %v", errOpen)
		}
	}

	authSvc := qwenwork.NewAuth(cfg)
	var result *qwenwork.DeviceTokenResult
	deadline := time.Now().Add(qwenwork.DeviceFlowTTL)
	for {
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("qwenwork login: timed out waiting for authorization")
		}
		pollResult, err := authSvc.PollDeviceToken(ctx, state, nonce)
		if err != nil {
			return nil, fmt.Errorf("qwenwork login: %w", err)
		}
		if pollResult != nil && pollResult.Done {
			result = pollResult.Result
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	httpClient := util.SetProxy(&cfg.SDKConfig, &http.Client{Timeout: 30 * time.Second})
	identity := qwenwork.FetchUserIdentity(ctx, httpClient, qwenwork.DefaultOrigin, result.Token)
	record := qwenwork.BuildAuthRecord(result, identity, machineID, qwenwork.DefaultOrigin)
	if record == nil {
		return nil, fmt.Errorf("qwenwork login: failed to build auth record")
	}
	ts := qwenwork.StorageFromAuth(record)
	ts.Metadata = record.Metadata
	record.Storage = ts
	record.NextRefreshAfter = qwenwork.NextRefreshAfter(result.ExpiresAt)
	fmt.Println("QwenWork authentication successful")
	return record, nil
}
