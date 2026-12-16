package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	lobsterauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/lobsterai"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type stubLobsterAICheckinService struct {
	activity    *lobsterauth.CheckinActivity
	activityErr error
	result      *lobsterauth.CheckinResult
	resultErr   error
}

func (s *stubLobsterAICheckinService) FetchCheckinActivity(_ context.Context, _ string) (*lobsterauth.CheckinActivity, error) {
	return s.activity, s.activityErr
}

func (s *stubLobsterAICheckinService) DailyCheckin(_ context.Context, _ string) (*lobsterauth.CheckinResult, error) {
	return s.result, s.resultErr
}

func TestLobsterAICheckinHandlersReturnActivityAndClaim(t *testing.T) {
	gin.SetMode(gin.TestMode)

	stub := &stubLobsterAICheckinService{
		activity: &lobsterauth.CheckinActivity{
			SlotState:      "available",
			ActivityCode:   "daily-1",
			ConfigRevision: 2,
			Actions:        []string{"check_in"},
			Available:      true,
			ClientVersion:  "2026.12.11",
		},
		result: &lobsterauth.CheckinResult{
			SlotState:     "available",
			ActivityCode:  "daily-1",
			Claimed:       true,
			ClaimedToday:  true,
			Verified:      true,
			RewardCredits: 100,
			ClientVersion: "2026.12.11",
		},
	}
	originalFactory := newLobsterAICheckinService
	newLobsterAICheckinService = func(*config.Config, string) (lobsterAICheckinService, error) {
		return stub, nil
	}
	t.Cleanup(func() { newLobsterAICheckinService = originalFactory })

	auth := &coreauth.Auth{
		ID:       "lobsterai-checkin.json",
		FileName: "lobsterai-checkin.json",
		Provider: lobsterAIProvider,
		Metadata: map[string]any{"access_token": "fixture-access"},
	}
	handler := newLobsterAIQuotaHandler(t, auth)
	auth.EnsureIndex()

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/lobsterai-checkin?auth_index="+auth.Index, nil)
	handler.GetLobsterAICheckin(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	var getPayload struct {
		Activity *lobsterauth.CheckinActivity `json:"activity"`
	}
	if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &getPayload); errUnmarshal != nil {
		t.Fatalf("decode GET response: %v", errUnmarshal)
	}
	if getPayload.Activity == nil || getPayload.Activity.ActivityCode != "daily-1" || !getPayload.Activity.Available {
		t.Fatalf("activity = %#v, want the stub activity", getPayload.Activity)
	}

	recorder = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/lobsterai-checkin?auth_index="+auth.Index, nil)
	handler.PostLobsterAICheckin(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("POST status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	var postPayload struct {
		Result *lobsterauth.CheckinResult `json:"result"`
	}
	if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &postPayload); errUnmarshal != nil {
		t.Fatalf("decode POST response: %v", errUnmarshal)
	}
	if postPayload.Result == nil || !postPayload.Result.Claimed || postPayload.Result.RewardCredits != 100 {
		t.Fatalf("result = %#v, want a claimed result", postPayload.Result)
	}
}

func TestLobsterAICheckinHandlerRejectsUnknownCredential(t *testing.T) {
	gin.SetMode(gin.TestMode)

	handler := newLobsterAIQuotaHandler(t)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/lobsterai-checkin?auth_index=missing", nil)
	handler.GetLobsterAICheckin(ctx)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
	}
}
