package management

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const qoderAutoCheckinRetryInterval = dailyRetry

type qoderAutoCheckinRunState = dailyRun

func qoderConfirmed(campaigns, results []map[string]any) bool {
	if len(campaigns) == 0 {
		return false
	}
	expected := 0
	for _, item := range campaigns {
		switch strings.ToUpper(strings.TrimSpace(anyToStringValue(item["claim_status"]))) {
		case "CLAIMED", "ALREADY_CLAIMED":
		case "CLAIMABLE":
			expected++
		default:
			return false
		}
	}
	if len(results) != expected {
		return false
	}
	for _, r := range results {
		if ok, _ := r["ok"].(bool); !ok {
			return false
		}
	}
	return true
}

func (h *Handler) attemptQoder(ctx context.Context, auth *coreauth.Auth) bool {
	campaigns, results, errClaim := h.claimQoderCampaigns(ctx, auth)
	if errClaim != nil {
		log.WithError(errClaim).Debug("qoder check-in failed")
		return false
	}
	return qoderConfirmed(campaigns, results)
}

func (h *Handler) StartQoderAutoCheckin(ctx context.Context) {
	if h != nil {
		h.qoderDaily.start(ctx, h, "qoder", h.attemptQoder)
	}
}

func (h *Handler) sweepQoderAutoCheckin(ctx context.Context, now time.Time, runs map[string]dailyRun) {
	worker := dailyCheckins{runs: runs}
	worker.sweep(ctx, h, "qoder", now, h.attemptQoder, nil)
}

func (h *Handler) qoderAutoCheckinEnabled() bool {
	enabled, _ := h.dailySettings("qoder")
	return enabled
}

func (h *Handler) GetQoderAutoCheckin(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"qoder-auto-checkin": h.qoderAutoCheckinEnabled()})
}

func (h *Handler) PutQoderAutoCheckin(c *gin.Context) { h.putCheckinToggle(c, "qoder") }
