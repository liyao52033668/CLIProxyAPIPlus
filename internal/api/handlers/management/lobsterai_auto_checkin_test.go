package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	lobsterauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/lobsterai"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type countingLobsterAICheckinService struct {
	results []*lobsterauth.CheckinResult
	errs    []error
	calls   int
	tokens  []string
}

func (s *countingLobsterAICheckinService) FetchCheckinActivity(_ context.Context, _ string) (*lobsterauth.CheckinActivity, error) {
	return &lobsterauth.CheckinActivity{}, nil
}

func (s *countingLobsterAICheckinService) DailyCheckin(_ context.Context, accessToken string) (*lobsterauth.CheckinResult, error) {
	s.tokens = append(s.tokens, accessToken)
	idx := s.calls
	s.calls++
	if idx < len(s.errs) && s.errs[idx] != nil {
		return nil, s.errs[idx]
	}
	if idx < len(s.results) {
		return s.results[idx], nil
	}
	return &lobsterauth.CheckinResult{Verified: true}, nil
}

func TestLobsterAIAutoCheckinSweepTargetsEnabledLobsterAIOnlyAndRepeatsOnNewDay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("MANAGEMENT_PASSWORD", "")

	enabled := true
	cfg := &config.Config{AuthDir: t.TempDir(), LobsterAI: config.LobsterAIConfig{AutoCheckin: &enabled}}
	manager := coreauth.NewManager(&memoryAuthStore{}, nil, nil)
	active := &coreauth.Auth{
		ID:       "lobsterai-active.json",
		FileName: "lobsterai-active.json",
		Provider: lobsterAIProvider,
		Metadata: map[string]any{"access_token": "active-token"},
	}
	disabled := &coreauth.Auth{
		ID:       "lobsterai-disabled.json",
		FileName: "lobsterai-disabled.json",
		Provider: lobsterAIProvider,
		Disabled: true,
		Metadata: map[string]any{"access_token": "disabled-token"},
	}
	other := &coreauth.Auth{
		ID:       "qoder.json",
		FileName: "qoder.json",
		Provider: "qoder",
		Metadata: map[string]any{"access_token": "qoder-token"},
	}
	for _, record := range []*coreauth.Auth{active, disabled, other} {
		if _, errRegister := manager.Register(context.Background(), record); errRegister != nil {
			t.Fatalf("register %s: %v", record.ID, errRegister)
		}
	}

	stub := &countingLobsterAICheckinService{results: []*lobsterauth.CheckinResult{
		{Verified: true, RewardCredits: 20},
		{Verified: true, RewardCredits: 30},
	}}
	originalFactory := newLobsterAICheckinService
	newLobsterAICheckinService = func(*config.Config, string) (lobsterAICheckinService, error) {
		return stub, nil
	}
	t.Cleanup(func() { newLobsterAICheckinService = originalFactory })

	handler := NewHandlerWithoutConfigFilePath(cfg, manager)
	runs := make(map[string]lobsterAIAutoCheckinRunState)

	dayOne := time.Date(2026, 12, 16, 0, 5, 0, 0, time.Local)
	handler.sweepLobsterAIAutoCheckin(context.Background(), dayOne, runs)
	if stub.calls != 1 {
		t.Fatalf("day one sweep calls = %d, want 1", stub.calls)
	}
	if got := stub.tokens[0]; got != "active-token" {
		t.Fatalf("day one token = %q, want active-token", got)
	}

	// A second tick on the same day must not repeat a succeeded credential.
	handler.sweepLobsterAIAutoCheckin(context.Background(), dayOne.Add(time.Minute), runs)
	if stub.calls != 1 {
		t.Fatalf("same-day repeat calls = %d, want 1", stub.calls)
	}

	// A new day sweeps again.
	handler.sweepLobsterAIAutoCheckin(context.Background(), dayOne.Add(24*time.Hour), runs)
	if stub.calls != 2 {
		t.Fatalf("next-day calls = %d, want 2", stub.calls)
	}
}

func TestLobsterAIAutoCheckinSweepRetriesFailuresAndSkipsWhenDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("MANAGEMENT_PASSWORD", "")

	enabled := true
	cfg := &config.Config{AuthDir: t.TempDir(), LobsterAI: config.LobsterAIConfig{AutoCheckin: &enabled}}
	manager := coreauth.NewManager(&memoryAuthStore{}, nil, nil)
	active := &coreauth.Auth{
		ID:       "lobsterai-active.json",
		FileName: "lobsterai-active.json",
		Provider: lobsterAIProvider,
		Metadata: map[string]any{"access_token": "active-token"},
	}
	if _, errRegister := manager.Register(context.Background(), active); errRegister != nil {
		t.Fatalf("register active: %v", errRegister)
	}

	stub := &countingLobsterAICheckinService{
		errs: []error{errLobsterAIAccessTokenMissing, nil},
	}
	originalFactory := newLobsterAICheckinService
	newLobsterAICheckinService = func(*config.Config, string) (lobsterAICheckinService, error) {
		return stub, nil
	}
	t.Cleanup(func() { newLobsterAICheckinService = originalFactory })

	handler := NewHandlerWithoutConfigFilePath(cfg, manager)
	now := time.Date(2026, 12, 16, 0, 5, 0, 0, time.Local)
	runs := make(map[string]lobsterAIAutoCheckinRunState)

	handler.sweepLobsterAIAutoCheckin(context.Background(), now, runs)
	if stub.calls != 1 {
		t.Fatalf("first sweep calls = %d, want 1", stub.calls)
	}
	// Inside the retry window the failed credential is not attempted again.
	handler.sweepLobsterAIAutoCheckin(context.Background(), now.Add(time.Minute), runs)
	if stub.calls != 1 {
		t.Fatalf("early retry sweep calls = %d, want 1", stub.calls)
	}
	// After the retry window it is attempted and succeeds.
	handler.sweepLobsterAIAutoCheckin(context.Background(), now.Add(lobsterAIAutoCheckinRetryInterval+time.Second), runs)
	if stub.calls != 2 {
		t.Fatalf("late retry sweep calls = %d, want 2", stub.calls)
	}

	disabledCfg := &config.Config{AuthDir: t.TempDir()}
	disabledHandler := NewHandlerWithoutConfigFilePath(disabledCfg, manager)
	disabledHandler.sweepLobsterAIAutoCheckin(context.Background(), now.Add(48*time.Hour), runs)
	if stub.calls != 2 {
		t.Fatalf("disabled sweep calls = %d, want 2", stub.calls)
	}
}

func TestLobsterAIAutoCheckinHandlersPersistToggle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("MANAGEMENT_PASSWORD", "")

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	initial := "port: 8317\n"
	if errWrite := os.WriteFile(configPath, []byte(initial), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	cfg := &config.Config{}
	handler := NewHandler(cfg, configPath, nil)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/lobsterai-auto-checkin", nil)
	handler.GetLobsterAIAutoCheckin(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", recorder.Code)
	}
	var getPayload map[string]any
	if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &getPayload); errUnmarshal != nil {
		t.Fatalf("decode GET: %v", errUnmarshal)
	}
	if enabled, _ := getPayload["lobsterai-auto-checkin"].(bool); enabled {
		t.Fatalf("default lobsterai-auto-checkin = %#v, want false", getPayload["lobsterai-auto-checkin"])
	}

	recorder = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/v0/management/lobsterai-auto-checkin", strings.NewReader(`{"value":true}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	handler.PutLobsterAIAutoCheckin(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	var putPayload map[string]any
	if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &putPayload); errUnmarshal != nil {
		t.Fatalf("decode PUT: %v", errUnmarshal)
	}
	if enabled, _ := putPayload["lobsterai-auto-checkin"].(bool); !enabled {
		t.Fatalf("PUT lobsterai-auto-checkin = %#v, want true", putPayload["lobsterai-auto-checkin"])
	}
	if !cfg.LobsterAI.AutoCheckinEnabled() {
		t.Fatal("in-memory config not updated")
	}

	// Round-trip through disk with a fresh config load.
	saved, errLoad := config.LoadConfigOptional(configPath, false)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional: %v", errLoad)
	}
	if !saved.LobsterAI.AutoCheckinEnabled() {
		t.Fatal("persisted lobsterai.auto-checkin = false, want true")
	}

	// Turning the switch off must persist an explicit false.
	recorder = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/v0/management/lobsterai-auto-checkin", strings.NewReader(`{"value":false}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	handler.PutLobsterAIAutoCheckin(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT false status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if cfg.LobsterAI.AutoCheckinEnabled() {
		t.Fatal("in-memory config stayed enabled after explicit false")
	}
	saved, errLoad = config.LoadConfigOptional(configPath, false)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional after false: %v", errLoad)
	}
	if saved.LobsterAI.AutoCheckinEnabled() {
		t.Fatal("persisted lobsterai.auto-checkin = true, want explicit false")
	}
	if saved.LobsterAI.AutoCheckin == nil {
		t.Fatal("persisted lobsterai.auto-checkin is nil, want explicit false pointer")
	}
}
