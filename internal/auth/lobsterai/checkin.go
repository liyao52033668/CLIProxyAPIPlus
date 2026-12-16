package lobsterai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// DefaultUpdateAPIURL is the official client update endpoint. The client
	// version it reports gates features such as the daily check-in activity
	// slot, where stale versions see slotState=empty.
	DefaultUpdateAPIURL = "https://api-overmind.youdao.com/openapi/get/luna/hardware/lobsterai/prod/update"
	// clientVersionCacheTTL bounds successful version probes.
	clientVersionCacheTTL = time.Hour
	// clientVersionFailureTTL bounds failed probes before falling back again.
	clientVersionFailureTTL = 10 * time.Minute
	// checkinPlacement is the sidebar slot that hosts the daily check-in.
	checkinPlacement = "desktop_sidebar"
)

// clientVersionUpdateURL is a package-level seam so tests can serve the update
// payload from httptest without touching the public endpoint.
var clientVersionUpdateURL = DefaultUpdateAPIURL

// clientVersionCache caches the probed official client version. The zero value
// means "not probed" and falls back to the pinned ClientVersion constant.
var clientVersionCache struct {
	sync.Mutex
	probing   chan struct{}
	value     string
	expiresAt time.Time
}

// currentClientVersion returns the cached upstream version when fresh, or the
// pinned fallback constant otherwise.
func currentClientVersion() string {
	clientVersionCache.Lock()
	defer clientVersionCache.Unlock()
	if clientVersionCache.value != "" && time.Now().Before(clientVersionCache.expiresAt) {
		return clientVersionCache.value
	}
	return ClientVersion
}

// resetClientVersionCache clears the probe cache; tests use it to keep cases
// independent.
func resetClientVersionCache() {
	clientVersionCache.Lock()
	clientVersionCache.value = ""
	clientVersionCache.expiresAt = time.Time{}
	clientVersionCache.Unlock()
}

// FetchClientVersion probes the official update endpoint and returns the
// current desktop client version. Successful probes are cached for an hour;
// failures fall back to ClientVersion and retry after a short window.
func (s *Service) FetchClientVersion(ctx context.Context) string {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		clientVersionCache.Lock()
		fallback := clientVersionCache.value
		if fallback == "" {
			fallback = ClientVersion
		}
		if ctx.Err() != nil || s == nil || time.Now().Before(clientVersionCache.expiresAt) {
			clientVersionCache.Unlock()
			return fallback
		}
		if pending := clientVersionCache.probing; pending != nil {
			clientVersionCache.Unlock()
			select {
			case <-ctx.Done():
				return fallback
			case <-pending:
				continue
			}
		}
		pending := make(chan struct{})
		clientVersionCache.probing = pending
		clientVersionCache.Unlock()
		version, ok := s.probeClientVersion(ctx)
		clientVersionCache.Lock()
		if ok {
			clientVersionCache.value = version
			clientVersionCache.expiresAt = time.Now().Add(clientVersionCacheTTL)
			fallback = version
		} else if ctx.Err() == nil {
			clientVersionCache.value = fallback
			clientVersionCache.expiresAt = time.Now().Add(clientVersionFailureTTL)
		}
		clientVersionCache.probing = nil
		close(pending)
		clientVersionCache.Unlock()
		if !ok {
			log.Debug("lobsterai: using cached or default client version")
		}
		return fallback
	}
}

var clientVersionPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}([+-][A-Za-z0-9.-]+)?$`)

func (s *Service) probeClientVersion(ctx context.Context) (string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, errNew := http.NewRequestWithContext(ctx, http.MethodGet, clientVersionUpdateURL, nil)
	if errNew != nil {
		return "", false
	}
	req.Header.Set("Accept", "application/json")
	client := s.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		return "", false
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("lobsterai: close update response failed")
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBody))
		return "", false
	}
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if errRead != nil {
		return "", false
	}
	var probe struct {
		Code int `json:"code"`
		Data struct {
			Value struct {
				Version string `json:"version"`
			} `json:"value"`
		} `json:"data"`
	}
	if errUnmarshal := json.Unmarshal(raw, &probe); errUnmarshal != nil {
		return "", false
	}
	version := strings.TrimSpace(probe.Data.Value.Version)
	if (probe.Code != 0 && probe.Code != 200) || len(version) > 64 || !clientVersionPattern.MatchString(version) {
		return "", false
	}
	return version, true
}

// CheckinActivity describes the daily check-in slot state for an account.
type CheckinActivity struct {
	SlotState      string   `json:"slot_state"`
	ActivityCode   string   `json:"activity_code,omitempty"`
	ConfigRevision int      `json:"config_revision,omitempty"`
	ClaimedToday   bool     `json:"claimed_today"`
	Actions        []string `json:"actions,omitempty"`
	Available      bool     `json:"available"`
	ClientVersion  string   `json:"client_version,omitempty"`
}

// CheckinResult reports the outcome of a daily check-in attempt.
type CheckinResult struct {
	SlotState         string  `json:"slot_state"`
	ActivityCode      string  `json:"activity_code,omitempty"`
	ConfigRevision    int     `json:"config_revision,omitempty"`
	Claimed           bool    `json:"claimed"`
	AlreadyClaimed    bool    `json:"already_claimed"`
	ClaimedToday      bool    `json:"claimed_today"`
	Verified          bool    `json:"verified"`
	RewardCredits     float64 `json:"reward_credits,omitempty"`
	ClientVersion     string  `json:"client_version,omitempty"`
	ActionUnavailable bool    `json:"action_unavailable,omitempty"`
	NoActivityFound   bool    `json:"no_activity_found,omitempty"`
}

type checkinSlotPayload struct {
	SlotState string `json:"slotState"`
	Activity  *struct {
		ActivityCode   string `json:"activityCode"`
		ConfigRevision int    `json:"configRevision"`
	} `json:"activity"`
}

type checkinContextPayload struct {
	State struct {
		ClaimedToday bool `json:"claimedToday"`
	} `json:"state"`
	Actions []string `json:"actions"`
}

// FetchCheckinActivity reads the current check-in slot and context without
// claiming anything.
func (s *Service) FetchCheckinActivity(ctx context.Context, accessToken string) (*CheckinActivity, error) {
	if s == nil {
		return nil, errors.New("lobsterai: missing service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("lobsterai: access token is required")
	}
	version := s.FetchClientVersion(ctx)
	slot, errSlot := s.fetchCheckinSlot(ctx, accessToken, version)
	if errSlot != nil {
		return nil, errSlot
	}
	activity := &CheckinActivity{
		SlotState:     strings.TrimSpace(slot.SlotState),
		ClientVersion: version,
	}
	if strings.TrimSpace(slot.SlotState) != "available" || slot.Activity == nil || strings.TrimSpace(slot.Activity.ActivityCode) == "" {
		return activity, nil
	}
	activity.ActivityCode = strings.TrimSpace(slot.Activity.ActivityCode)
	activity.ConfigRevision = slot.Activity.ConfigRevision
	activity.Available = true
	contextPayload, errContext := s.fetchCheckinContext(ctx, accessToken, version, activity.ActivityCode, activity.ConfigRevision)
	if errContext != nil {
		return nil, errContext
	}
	activity.ClaimedToday = contextPayload.State.ClaimedToday
	activity.Actions = append([]string(nil), contextPayload.Actions...)
	return activity, nil
}

// DailyCheckin runs the idempotent client-activities check-in flow: read the
// slot, read the context, submit check_in with an idempotency key, then verify
// claimedToday flipped. Already-claimed and no-activity states return a result
// without error.
func (s *Service) DailyCheckin(ctx context.Context, accessToken string) (*CheckinResult, error) {
	if s == nil {
		return nil, errors.New("lobsterai: missing service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("lobsterai: access token is required")
	}
	version := s.FetchClientVersion(ctx)
	slot, errSlot := s.fetchCheckinSlot(ctx, accessToken, version)
	if errSlot != nil {
		return nil, errSlot
	}
	result := &CheckinResult{
		SlotState:     strings.TrimSpace(slot.SlotState),
		ClientVersion: version,
	}
	if strings.TrimSpace(slot.SlotState) != "available" || slot.Activity == nil || strings.TrimSpace(slot.Activity.ActivityCode) == "" {
		result.NoActivityFound = true
		return result, nil
	}
	result.ActivityCode = strings.TrimSpace(slot.Activity.ActivityCode)
	result.ConfigRevision = slot.Activity.ConfigRevision

	contextPayload, errContext := s.fetchCheckinContext(ctx, accessToken, version, result.ActivityCode, result.ConfigRevision)
	if errContext != nil {
		return nil, errContext
	}
	result.ClaimedToday = contextPayload.State.ClaimedToday
	if contextPayload.State.ClaimedToday || !containsString(contextPayload.Actions, "check_in") {
		result.ActionUnavailable = !contextPayload.State.ClaimedToday
		result.AlreadyClaimed = contextPayload.State.ClaimedToday
		result.Verified = contextPayload.State.ClaimedToday
		return result, nil
	}

	idempotencyKey, errUUID := NewInstallationUUID()
	if errUUID != nil {
		return nil, errUUID
	}
	actionURL := fmt.Sprintf("%s/api/client-activities/%s/actions/check_in",
		s.ServerBase(), url.PathEscape(result.ActivityCode))
	response, errAction := s.doActivityEnvelope(ctx, accessToken, version, http.MethodPost, actionURL, map[string]any{
		"configRevision": result.ConfigRevision,
		"idempotencyKey": idempotencyKey,
		"payload":        map[string]any{},
	})
	if errAction != nil {
		return nil, errAction
	}
	result.Claimed = true
	var actionPayload struct {
		Result struct {
			RewardCredits float64 `json:"rewardCredits"`
		} `json:"result"`
	}
	if errUnmarshal := json.Unmarshal(response, &actionPayload); errUnmarshal == nil {
		result.RewardCredits = actionPayload.Result.RewardCredits
	} else {
		log.Debug("lobsterai: invalid check-in reward response")
	}

	// Verify the claim actually registered; an idempotent re-read of the
	// context reports claimedToday=true only after the server accepted it.
	after, errVerify := s.fetchCheckinContext(ctx, accessToken, version, result.ActivityCode, result.ConfigRevision)
	if errVerify != nil {
		log.Debug("lobsterai: check-in verification unavailable")
		return result, nil
	}
	result.ClaimedToday = after.State.ClaimedToday
	result.Verified = after.State.ClaimedToday
	if !after.State.ClaimedToday {
		return nil, errors.New("lobsterai: check-in submitted but claimedToday is still false")
	}
	return result, nil
}

// fetchCheckinSlot reads the activity slot for the client version.
func (s *Service) fetchCheckinSlot(ctx context.Context, accessToken, version string) (*checkinSlotPayload, error) {
	params := url.Values{}
	params.Set("placement", checkinPlacement)
	params.Set("clientVersion", version)
	params.Set("containerApiVersion", "2")
	params.Set("platform", "win32")
	slotURL := s.ServerBase() + "/api/client-activities/slot?" + params.Encode()
	data, errData := s.doActivityEnvelope(ctx, accessToken, version, http.MethodGet, slotURL, nil)
	if errData != nil {
		return nil, errData
	}
	var slot checkinSlotPayload
	if errUnmarshal := json.Unmarshal(data, &slot); errUnmarshal != nil {
		return nil, fmt.Errorf("lobsterai: parse checkin slot: %w", errUnmarshal)
	}
	return &slot, nil
}

// fetchCheckinContext reads the activity state and available actions.
func (s *Service) fetchCheckinContext(ctx context.Context, accessToken, version, activityCode string, configRevision int) (*checkinContextPayload, error) {
	contextURL := fmt.Sprintf("%s/api/client-activities/%s/context?configRevision=%d",
		s.ServerBase(), url.PathEscape(activityCode), configRevision)
	data, errData := s.doActivityEnvelope(ctx, accessToken, version, http.MethodGet, contextURL, nil)
	if errData != nil {
		return nil, errData
	}
	var payload checkinContextPayload
	if errUnmarshal := json.Unmarshal(data, &payload); errUnmarshal != nil {
		return nil, fmt.Errorf("lobsterai: parse checkin context: %w", errUnmarshal)
	}
	return &payload, nil
}

// doActivityEnvelope performs a client-activities request using the version
// resolved for this flow and unwraps the response envelope.
func (s *Service) doActivityEnvelope(ctx context.Context, accessToken, version, method, endpoint string, body map[string]any) (json.RawMessage, error) {
	if s == nil {
		return nil, errors.New("lobsterai: missing service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var reader io.Reader
	if body != nil {
		raw, errMarshal := json.Marshal(body)
		if errMarshal != nil {
			return nil, fmt.Errorf("lobsterai: encode request: %w", errMarshal)
		}
		reader = bytes.NewReader(raw)
	}
	req, errNew := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if errNew != nil {
		return nil, fmt.Errorf("lobsterai: build request: %w", errNew)
	}
	if token := strings.TrimSpace(accessToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", clientUserAgent(version))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return s.doEnvelope(req)
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
