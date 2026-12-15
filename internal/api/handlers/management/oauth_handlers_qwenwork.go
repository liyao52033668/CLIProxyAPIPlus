package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	qwenworkauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qwenwork"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// qwenworkLoginPollTimeout bounds how long a pending device-flow login waits.
	qwenworkLoginPollTimeout = 5 * time.Minute
	// qwenworkLoginPollInterval paces device-token polls.
	qwenworkLoginPollInterval = 2 * time.Second
	// qwenworkQuotaMaxBodyBytes caps upstream JSON responses read by quota lookups.
	qwenworkQuotaMaxBodyBytes = 4 << 20
)

var (
	// qwenworkQuotaValidateOrigin guards credential origin overrides against SSRF.
	// It is a package-level seam so tests can target a loopback httptest server.
	qwenworkQuotaValidateOrigin = qwenworkauth.ValidateOrigin
	// qwenworkReadLocalAuth reads local desktop credentials; replaceable in tests.

)

// RequestQwenworkToken implements GET /v0/management/qwenwork-auth-url.
// QwenWork uses a PKCE device-code flow (no local callback): the browser opens
// the account-selection URL, and CPA polls /api/v1/deviceToken/poll until the
// user finishes signing in.
func (h *Handler) RequestQwenworkToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing QwenWork authentication...")

	verifier, challenge := qwenworkauth.NewPKCE()
	nonce := qwenworkauth.NewUUID()
	machineID := qwenworkauth.NewUUID()
	state := &qwenworkauth.LoginState{
		Verifier:  verifier,
		Challenge: challenge,
		Nonce:     nonce,
		MachineID: machineID,
		CreatedAt: time.Now(),
	}
	authURL, err := qwenworkauth.BuildDeviceURL(state)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to build QwenWork login URL"})
		return
	}

	RegisterOAuthSession(nonce, qwenworkauth.ProviderID)

	authSvc := qwenworkauth.NewAuth(h.cfg)
	go h.pollQwenworkLogin(ctx, nonce, state, authSvc)

	c.JSON(http.StatusOK, gin.H{
		"status": "ok",
		"url":    authURL,
		"state":  nonce,
		"flow":   "device",
	})
}

// pollQwenworkLogin polls the device-token endpoint until the login completes
// or the session is cancelled, then persists the credential file.
func (h *Handler) pollQwenworkLogin(ctx context.Context, nonce string, state *qwenworkauth.LoginState, authSvc *qwenworkauth.Auth) {
	pollCtx, cancel := context.WithTimeout(ctx, qwenworkLoginPollTimeout)
	defer cancel()
	go watchOAuthSessionCancel(pollCtx, cancel, nonce, qwenworkauth.ProviderID)

	fmt.Println("Waiting for QwenWork authentication...")
	for {
		pollResult, err := authSvc.PollDeviceToken(pollCtx, state, nonce)
		if err != nil {
			if !IsOAuthSessionPending(nonce, qwenworkauth.ProviderID) {
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				SetOAuthSessionError(nonce, "Authentication timed out")
				return
			}
			log.Errorf("QwenWork authentication failed: %v", err)
			SetOAuthSessionError(nonce, oauthSessionErrorWithCause("Authentication failed", err))
			return
		}
		if pollResult != nil && pollResult.Done && pollResult.Result != nil {
			h.saveQwenworkLogin(pollCtx, nonce, state, pollResult.Result)
			return
		}
		if !IsOAuthSessionPending(nonce, qwenworkauth.ProviderID) {
			return
		}
		select {
		case <-pollCtx.Done():
			if IsOAuthSessionPending(nonce, qwenworkauth.ProviderID) {
				SetOAuthSessionError(nonce, "Authentication timed out")
			}
			return
		case <-time.After(qwenworkLoginPollInterval):
		}
	}
}

func (h *Handler) saveQwenworkLogin(ctx context.Context, nonce string, state *qwenworkauth.LoginState, result *qwenworkauth.DeviceTokenResult) {
	if !IsOAuthSessionPending(nonce, qwenworkauth.ProviderID) {
		return
	}
	if result == nil || strings.TrimSpace(result.Token) == "" {
		log.Error("QwenWork token poll returned empty login token")
		SetOAuthSessionError(nonce, "Failed to exchange token")
		return
	}

	httpClient := helps.NewProxyAwareHTTPClient(ctx, h.cfg, nil, 30*time.Second)
	identity := qwenworkauth.FetchUserIdentity(ctx, httpClient, qwenworkauth.DefaultOrigin, result.Token)
	record := qwenworkauth.BuildAuthRecord(result, identity, state.MachineID, qwenworkauth.DefaultOrigin)
	if record == nil {
		SetOAuthSessionError(nonce, "Failed to build the QwenWork credential")
		return
	}
	ts := qwenworkauth.StorageFromAuth(record)
	ts.Metadata = record.Metadata
	record.Storage = ts
	record.NextRefreshAfter = qwenworkauth.NextRefreshAfter(result.ExpiresAt)

	if errGuard := guardOAuthSessionPendingForSave(nonce, qwenworkauth.ProviderID); errGuard != nil {
		return
	}
	savedPath, errSave := h.saveTokenRecord(ctx, record)
	if errSave != nil {
		log.Errorf("Failed to save QwenWork token to file: %v", errSave)
		SetOAuthSessionError(nonce, "Failed to save token to file")
		return
	}

	completeOAuthSuccess(nonce, qwenworkauth.ProviderID)
	fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
	fmt.Println("You can now use QwenWork services through this CLI")
}

// qwenworkAccountContext mirrors the account-context endpoint payload.
type qwenworkAccountContext struct {
	Data struct {
		Plan struct {
			Name            string  `json:"name"`
			IsPersonal      bool    `json:"is_personal_version"`
			NextRefreshDate *string `json:"next_refresh_date"`
			NextDueDate     *string `json:"next_due_date"`
		} `json:"plan"`
		Quota struct {
			Remaining *float64 `json:"remaining"`
			Total     *float64 `json:"total"`
		} `json:"quota"`
	} `json:"data"`
}

type qwenworkWalletBalance struct {
	TotalBalance *float64 `json:"total_balance"`
}

type qwenworkActiveWallet struct {
	Balance *float64 `json:"balance"`
	ValidTo string   `json:"valid_to"`
}

type qwenworkWallets struct {
	Data struct {
		ActiveWallets struct {
			Wallets []qwenworkActiveWallet `json:"wallets"`
		} `json:"active_wallets"`
		DailyCredits    qwenworkWalletBalance `json:"daily_credits"`
		LongtermCredits qwenworkWalletBalance `json:"longterm_credits"`
		MonthlyCredits  qwenworkWalletBalance `json:"monthly_credits"`
	} `json:"data"`
}

// GetQwenworkQuota reports the plan and remaining credits for one QwenWork
// credential.
//
//	GET /v0/management/qwenwork-quota?auth_index=<AUTH_INDEX>
func (h *Handler) GetQwenworkQuota(c *gin.Context) {
	authIndex := strings.TrimSpace(c.Query("auth_index"))
	if authIndex == "" {
		authIndex = strings.TrimSpace(c.Query("authIndex"))
	}
	if authIndex == "" {
		authIndex = strings.TrimSpace(c.Query("AuthIndex"))
	}

	auth := h.findQwenworkAuth(authIndex)
	if auth == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no qwenwork credential found"})
		return
	}
	creds := qwenworkauth.CredentialsFromAuth(auth)
	origin := strings.TrimRight(strings.TrimSpace(creds.Origin), "/")
	if strings.EqualFold(strings.TrimSpace(creds.AuthKind), "local") {
		local, errLocal := qwenworkReadLocalAuth(creds.AuthDir)
		if errLocal != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "qwenwork desktop client login state unavailable: " + errLocal.Error()})
			return
		}
		creds.Token = strings.TrimSpace(local.Token)
		if localOrigin := strings.TrimRight(strings.TrimSpace(local.Endpoints.APIOrigin), "/"); localOrigin != "" {
			origin = localOrigin
		}
	}
	if creds.Token == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "qwenwork login token not available"})
		return
	}
	validatedOrigin, errOrigin := qwenworkQuotaValidateOrigin(origin)
	if errOrigin != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "qwenwork credential origin is not allowed"})
		return
	}
	origin = validatedOrigin

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	httpClient := helps.NewProxyAwareHTTPClient(ctx, h.cfg, auth, 30*time.Second)

	var acct qwenworkAccountContext
	if err := qwenworkFetchJSON(ctx, httpClient, origin+"/api/v1/adapter/user/account-context?include=user,plan,quota", creds.Token, &acct); err != nil {
		log.WithError(err).Debug("qwenwork quota request failed")
		c.JSON(http.StatusBadGateway, gin.H{"error": "qwenwork quota request failed: " + err.Error()})
		return
	}
	var wallets qwenworkWallets
	_ = qwenworkFetchJSON(ctx, httpClient, origin+"/api/v1/adapter/user/wallets", creds.Token, &wallets)

	payload := gin.H{
		"plan_name":    acct.Data.Plan.Name,
		"is_personal":  acct.Data.Plan.IsPersonal,
		"quota_total":  acct.Data.Quota.Total,
		"quota_remain": acct.Data.Quota.Remaining,
		"monthly":      wallets.Data.MonthlyCredits.TotalBalance,
		"longterm":     wallets.Data.LongtermCredits.TotalBalance,
		"daily":        wallets.Data.DailyCredits.TotalBalance,
		"auth_index":   auth.EnsureIndex(),
		"auth_name":    auth.FileName,
	}
	if acct.Data.Plan.NextRefreshDate != nil {
		payload["next_refresh_date"] = *acct.Data.Plan.NextRefreshDate
	}
	if acct.Data.Plan.NextDueDate != nil {
		payload["next_due_date"] = *acct.Data.Plan.NextDueDate
	}
	c.JSON(http.StatusOK, payload)
}

func qwenworkFetchJSON(ctx context.Context, client *http.Client, url, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("qwenwork quota: close response: %v", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, qwenworkQuotaMaxBodyBytes)).Decode(out)
}

// findQwenworkAuth locates a QwenWork credential by auth index. An empty index
// selects the first enabled credential.
func (h *Handler) findQwenworkAuth(authIndex string) *coreauth.Auth {
	if h == nil || h.authManager == nil {
		return nil
	}
	authIndex = strings.TrimSpace(authIndex)
	var fallback *coreauth.Auth
	for _, auth := range h.authManager.List() {
		if auth == nil {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(auth.Provider), qwenworkauth.ProviderID) {
			continue
		}
		if authIndex != "" {
			auth.EnsureIndex()
			if auth.Index == authIndex {
				return auth
			}
			continue
		}
		if !auth.Disabled && fallback == nil {
			fallback = auth
		}
	}
	if authIndex == "" {
		return fallback
	}
	return nil
}
