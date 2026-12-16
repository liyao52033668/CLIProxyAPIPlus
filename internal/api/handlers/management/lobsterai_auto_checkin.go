package management

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	lobsterauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/lobsterai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const lobsterAIAutoCheckinRetryInterval = dailyRetry

type lobsterAIAutoCheckinRunState = dailyRun

func lobsterConfirmed(r *lobsterauth.CheckinResult) bool {
	return r != nil && !r.NoActivityFound && !r.ActionUnavailable && (r.Verified || r.AlreadyClaimed || r.ClaimedToday)
}

func (h *Handler) lobsterAICheckinForAuth(ctx context.Context, auth *coreauth.Auth) (*lobsterauth.CheckinResult, error) {
	service, token, err := h.prepareLobsterAICheckin(ctx, auth)
	if err != nil {
		return nil, err
	}
	return service.DailyCheckin(ctx, token)
}

func (h *Handler) attemptLobsterAI(ctx context.Context, auth *coreauth.Auth) bool {
	r, errCheckin := h.lobsterAICheckinForAuth(ctx, auth)
	if errCheckin != nil || !lobsterConfirmed(r) {
		log.Debug("lobsterai check-in pending or unavailable")
		return false
	}
	if r.Claimed {
		log.Infof("lobsterai: claimed (reward=%g)", r.RewardCredits)
	} else {
		log.Debug("lobsterai: already claimed today")
	}
	return true
}

func (h *Handler) StartLobsterAIAutoCheckin(ctx context.Context) {
	if h != nil {
		h.lobsterDaily.start(ctx, h, lobsterAIProvider, h.attemptLobsterAI)
	}
}

func (h *Handler) sweepLobsterAIAutoCheckin(ctx context.Context, now time.Time, runs map[string]dailyRun) {
	worker := dailyCheckins{runs: runs}
	worker.sweep(ctx, h, lobsterAIProvider, now, h.attemptLobsterAI, nil)
}

func (h *Handler) lobsterAIAutoCheckinEnabled() bool {
	enabled, _ := h.dailySettings(lobsterAIProvider)
	return enabled
}

func (h *Handler) GetLobsterAIAutoCheckin(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"lobsterai-auto-checkin": h.lobsterAIAutoCheckinEnabled()})
}

func (h *Handler) PutLobsterAIAutoCheckin(c *gin.Context) { h.putCheckinToggle(c, lobsterAIProvider) }
