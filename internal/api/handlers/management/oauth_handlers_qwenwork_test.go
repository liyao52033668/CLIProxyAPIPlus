package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	qwenworkauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qwenwork"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func newQwenworkTestHandler(t *testing.T, cfg *config.Config, records ...*coreauth.Auth) *Handler {
	t.Helper()
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)

	manager := coreauth.NewManager(&memoryAuthStore{}, nil, nil)
	for _, record := range records {
		if _, errRegister := manager.Register(context.Background(), record); errRegister != nil {
			t.Fatalf("register auth %q: %v", record.ID, errRegister)
		}
	}
	return NewHandlerWithoutConfigFilePath(cfg, manager)
}

func TestRequestQwenworkTokenURLNonceMatchesState(t *testing.T) {
	h := newQwenworkTestHandler(t, &config.Config{AuthDir: t.TempDir()})
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/qwenwork-auth-url", nil)

	h.RequestQwenworkToken(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status string `json:"status"`
		URL    string `json:"url"`
		State  string `json:"state"`
		Flow   string `json:"flow"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	defer CancelOAuthSession(resp.State)

	parsed, err := url.Parse(resp.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	if got := parsed.Query().Get("nonce"); got == "" || got != resp.State {
		t.Fatalf("URL nonce %q != returned state %q", got, resp.State)
	}
	if resp.Flow != "device" {
		t.Fatalf("flow = %q, want device", resp.Flow)
	}
}

func TestPollQwenworkLoginMarksTimeoutAsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	h := newQwenworkTestHandler(t, &config.Config{AuthDir: t.TempDir()})
	nonce := "qwenwork-timeout-" + qwenworkauth.NewUUID()
	RegisterOAuthSession(nonce, qwenworkauth.ProviderID)
	defer CancelOAuthSession(nonce)

	authSvc := qwenworkauth.NewAuth(nil)
	authSvc.SetOrigin(server.URL)
	state := &qwenworkauth.LoginState{Verifier: "v", Challenge: "c", Nonce: nonce, MachineID: "m"}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	h.pollQwenworkLogin(ctx, nonce, state, authSvc)

	_, status, ok := GetOAuthSession(nonce)
	if !ok {
		t.Fatal("expected timed-out session to remain inspectable with error status")
	}
	if status != "Authentication timed out" {
		t.Fatalf("session status = %q, want %q", status, "Authentication timed out")
	}
}

func TestGetQwenworkQuotaOAuthLocalSSRFAndNilConfig(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer live-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			_, _ = w.Write([]byte(`{"data":{"plan":{"name":"Pro","is_personal_version":true,"next_refresh_date":"2026-08-01T00:00:00Z"},"quota":{"total":500,"remaining":300}}}`))
		case "/api/v1/adapter/user/wallets":
			_, _ = w.Write([]byte(`{"data":{"monthly_credits":{"total_balance":200},"longterm_credits":{"total_balance":80},"daily_credits":{"total_balance":20}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// 1. Disallowed SSRF origin must be rejected with 400 when default validator is active.
	ssrfAuth := &coreauth.Auth{
		ID:       "qwenwork-ssrf.json",
		FileName: "qwenwork-ssrf.json",
		Provider: qwenworkauth.ProviderID,
		Metadata: map[string]any{"token": "live-token", "origin": "http://127.0.0.1:12345"},
	}
	hSSRF := newQwenworkTestHandler(t, nil, ssrfAuth)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/qwenwork-quota", nil)
	hSSRF.GetQwenworkQuota(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("SSRF status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	// 2. Local auth with nil h.cfg reads ReadLocalAuth and returns merged quota + wallets.
	origValidator := qwenworkQuotaValidateOrigin
	origLocalReader := qwenworkReadLocalAuth
	t.Cleanup(func() {
		qwenworkQuotaValidateOrigin = origValidator
		qwenworkReadLocalAuth = origLocalReader
	})
	qwenworkQuotaValidateOrigin = func(raw string) (string, error) { return raw, nil }
	qwenworkReadLocalAuth = func(dir string) (*qwenworkauth.LocalAuth, error) {
		doc := &qwenworkauth.LocalAuth{Token: "live-token"}
		doc.Endpoints.APIOrigin = server.URL
		return doc, nil
	}

	localAuth := &coreauth.Auth{
		ID:       "qwenwork-local.json",
		FileName: "qwenwork-local.json",
		Provider: qwenworkauth.ProviderID,
		Metadata: map[string]any{"auth_kind": "local"},
	}
	hLocal := newQwenworkTestHandler(t, nil, localAuth)
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodGet, "/v0/management/qwenwork-quota", nil)
	hLocal.GetQwenworkQuota(c2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("local quota status = %d, want 200; body=%s", rec2.Code, rec2.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode quota payload: %v", err)
	}
	if payload["plan_name"] != "Pro" || payload["quota_total"] != float64(500) || payload["quota_remain"] != float64(300) ||
		payload["monthly"] != float64(200) || payload["longterm"] != float64(80) || payload["daily"] != float64(20) {
		t.Fatalf("unexpected quota payload: %#v", payload)
	}
}
