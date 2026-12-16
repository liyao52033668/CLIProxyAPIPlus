package management

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestQoderAutoCheckinSweepRunsOncePerDayAndSkipsWhenDisabled(t *testing.T) {
	origFactory := qoderCampaignTransportFactory
	t.Cleanup(func() { qoderCampaignTransportFactory = origFactory })

	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "qoder:auto1",
		Provider: "qoder",
		FileName: "qoder-auto1.json",
		Metadata: map[string]any{
			"security_oauth_token": "tok-123",
			"machine_token":        "fixture-machine",
			"machine_type":         "fixture-type",
			"uid":                  "uid-1",
		},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	var claimCalls int32
	qoderCampaignTransportFactory = func(_ *Handler, _ *coreauth.Auth) (http.RoundTripper, bool) {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && req.URL.Path == qoderCampaignsPath {
				payload := `{"campaigns":[{"campaignId":"c-1","claimStatus":"CLAIMABLE"}]}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(payload)),
				}, nil
			}
			if req.Method == http.MethodPost {
				atomic.AddInt32(&claimCalls, 1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"status":"CLAIMED"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}), false
	}

	enabled := false
	h := &Handler{
		cfg:         &config.Config{Qoder: config.QoderConfig{AutoCheckin: &enabled}},
		authManager: manager,
		apiCallResolver: staticAPICallResolver{
			"openapi.qoder.sh": {"93.184.216.34"},
		},
	}

	runs := make(map[string]qoderAutoCheckinRunState)
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.Local)

	// Disabled: no upstream calls.
	h.sweepQoderAutoCheckin(context.Background(), now, runs)
	if got := atomic.LoadInt32(&claimCalls); got != 0 {
		t.Fatalf("claimCalls while disabled = %d, want 0", got)
	}

	enabled = true
	h.sweepQoderAutoCheckin(context.Background(), now, runs)
	if got := atomic.LoadInt32(&claimCalls); got != 1 {
		t.Fatalf("claimCalls after first sweep = %d, want 1", got)
	}

	// Same day: skipped.
	h.sweepQoderAutoCheckin(context.Background(), now.Add(2*time.Hour), runs)
	if got := atomic.LoadInt32(&claimCalls); got != 1 {
		t.Fatalf("claimCalls after same-day sweep = %d, want 1", got)
	}

	// Next day: runs again.
	h.sweepQoderAutoCheckin(context.Background(), now.Add(24*time.Hour), runs)
	if got := atomic.LoadInt32(&claimCalls); got != 2 {
		t.Fatalf("claimCalls after next-day sweep = %d, want 2", got)
	}
}

func TestQoderAutoCheckinHandlerGetPutPersistsConfig(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("qoder:\n  identity-guard: true\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg := &config.Config{}
	h := &Handler{cfg: cfg, configFilePath: configPath}

	// GET defaults to false when unset.
	recGet := httptest.NewRecorder()
	cGet, _ := gin.CreateTestContext(recGet)
	cGet.Request = httptest.NewRequest(http.MethodGet, "/v0/management/qoder-auto-checkin", nil)
	h.GetQoderAutoCheckin(cGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", recGet.Code)
	}
	if !strings.Contains(recGet.Body.String(), `"qoder-auto-checkin":false`) {
		t.Fatalf("GET body = %s, want false", recGet.Body.String())
	}

	// PUT true persists to config and updates the in-memory flag.
	recPut := httptest.NewRecorder()
	cPut, _ := gin.CreateTestContext(recPut)
	cPut.Request = httptest.NewRequest(http.MethodPut, "/v0/management/qoder-auto-checkin", strings.NewReader(`{"value":true}`))
	cPut.Request.Header.Set("Content-Type", "application/json")
	h.PutQoderAutoCheckin(cPut)
	if recPut.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", recPut.Code, recPut.Body.String())
	}
	if !cfg.Qoder.AutoCheckinEnabled() {
		t.Fatal("cfg.Qoder.AutoCheckinEnabled() = false, want true after PUT")
	}
	saved, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatalf("read saved config: %v", errRead)
	}
	if !strings.Contains(string(saved), "auto-checkin: true") {
		t.Fatalf("saved config missing auto-checkin: true:\n%s", string(saved))
	}
}
