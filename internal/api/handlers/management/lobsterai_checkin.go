package management

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	lobsterauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/lobsterai"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// lobsterAICheckinService is the upstream contract the check-in handlers need.
// It is an interface so tests can stub the activity endpoints offline.
type lobsterAICheckinService interface {
	FetchCheckinActivity(ctx context.Context, accessToken string) (*lobsterauth.CheckinActivity, error)
	DailyCheckin(ctx context.Context, accessToken string) (*lobsterauth.CheckinResult, error)
}

var newLobsterAICheckinService = func(cfg *config.Config, baseURL string) (lobsterAICheckinService, error) {
	if cfg == nil {
		return nil, errors.New("config not available")
	}
	service := lobsterauth.NewService(util.SetProxy(&cfg.SDKConfig, &http.Client{}))
	if strings.TrimSpace(baseURL) != "" {
		validated, errValidate := lobsterAIQuotaBaseURLValidator(baseURL)
		if errValidate != nil {
			return nil, errValidate
		}
		service.SetValidatedServerBaseURL(validated)
	}
	return service, nil
}

// GetLobsterAICheckin reports the daily check-in slot state for one credential.
//
// Endpoint: GET /v0/management/lobsterai-checkin?auth_index=<index>
func (h *Handler) GetLobsterAICheckin(c *gin.Context) {
	h.lobsterAICheckin(c, false)
}

// PostLobsterAICheckin runs the idempotent daily check-in for one credential.
//
// Endpoint: POST /v0/management/lobsterai-checkin?auth_index=<index>
func (h *Handler) PostLobsterAICheckin(c *gin.Context) {
	h.lobsterAICheckin(c, true)
}

func (h *Handler) lobsterAICheckin(c *gin.Context, claim bool) {
	authIndex := checkinIndex(c)
	auth := h.findLobsterAIAuth(authIndex)
	if auth == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no lobsterai credential found"})
		return
	}
	ctx := c.Request.Context()
	service, accessToken, errService := h.prepareLobsterAICheckin(ctx, auth)
	if errService != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errService.Error()})
		return
	}
	auth.EnsureIndex()
	if claim {
		_, zone := h.dailySettings(lobsterAIProvider)
		now := time.Now()
		day := checkinDay(now, zone)
		if !h.lobsterDaily.begin(auth.ID, day, now, false) {
			c.JSON(http.StatusConflict, gin.H{"error": "check-in already in progress"})
			return
		}
		success := false
		defer func() { h.lobsterDaily.finish(auth.ID, day, time.Now(), success) }()
		result, errCheckin := service.DailyCheckin(ctx, accessToken)
		if errCheckin == nil && result == nil {
			errCheckin = errors.New("empty check-in response")
		}
		success = errCheckin == nil && lobsterConfirmed(result)
		if errCheckin != nil {
			log.WithError(errCheckin).Debug("lobsterai check-in failed")
			c.JSON(http.StatusBadGateway, gin.H{"error": "lobsterai check-in failed: " + errCheckin.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"auth_index": auth.Index,
			"auth_name":  auth.FileName,
			"result":     result,
		})
		return
	}
	activity, errActivity := service.FetchCheckinActivity(ctx, accessToken)
	if errActivity != nil {
		log.WithError(errActivity).Debug("lobsterai check-in status failed")
		c.JSON(http.StatusBadGateway, gin.H{"error": "lobsterai check-in status failed: " + errActivity.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"auth_index": auth.Index,
		"auth_name":  auth.FileName,
		"activity":   activity,
	})
}

var errLobsterAIAccessTokenMissing = errors.New("lobsterai access token not available")

func (h *Handler) prepareLobsterAICheckin(ctx context.Context, auth *coreauth.Auth) (lobsterAICheckinService, string, error) {
	if auth == nil {
		return nil, "", errLobsterAIAccessTokenMissing
	}
	creds := lobsterauth.CredentialsFromAuth(auth)
	token := creds.AccessToken
	if token == "" {
		resolved, errToken := h.resolveTokenForAuth(ctx, auth)
		if errToken != nil {
			return nil, "", errToken
		}
		token = resolved
	}
	if strings.TrimSpace(token) == "" {
		return nil, "", errLobsterAIAccessTokenMissing
	}
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil, "", errors.New("config not available")
	}
	local := &config.Config{SDKConfig: cfg.SDKConfig}
	if proxy := strings.TrimSpace(auth.ProxyURL); proxy != "" {
		local.ProxyURL = proxy
	}
	service, errService := newLobsterAICheckinService(local, creds.BaseURL)
	if errService != nil {
		return nil, "", errors.New("lobsterai credential base url is not allowed")
	}
	return service, token, nil
}
