package management

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type failingReadCloser struct {
	err error
}

func (f failingReadCloser) Read([]byte) (int, error) { return 0, f.err }
func (f failingReadCloser) Close() error             { return nil }

func TestFindQoderAuthNoFallbackOnExplicitInvalidIndex(t *testing.T) {
	t.Parallel()

	manager := coreauth.NewManager(nil, nil, nil)
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)

	qoderSecond := &coreauth.Auth{
		ID:        "qoder:b",
		Provider:  "qoder",
		CreatedAt: now.Add(time.Hour),
		Metadata:  map[string]any{"access_token": "tok-b"},
	}
	qoderFirst := &coreauth.Auth{
		ID:        "qoder:a",
		Provider:  "qoder",
		CreatedAt: now,
		Metadata:  map[string]any{"access_token": "tok-a"},
	}
	claudeAuth := &coreauth.Auth{
		ID:        "claude:1",
		Provider:  "claude",
		CreatedAt: now.Add(-time.Hour),
		Metadata:  map[string]any{"access_token": "tok-c"},
	}

	for _, a := range []*coreauth.Auth{qoderSecond, qoderFirst, claudeAuth} {
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatalf("register auth %s: %v", a.ID, err)
		}
	}

	h := &Handler{authManager: manager}

	// Explicit unknown auth_index must return nil, never fall back to another qoder account.
	if got := h.findQoderAuth("nonexistent-index"); got != nil {
		t.Fatalf("findQoderAuth(unknown) = %q, want nil", got.ID)
	}

	// Explicit auth_index of non-qoder provider must return nil.
	if got := h.findQoderAuth(claudeAuth.EnsureIndex()); got != nil {
		t.Fatalf("findQoderAuth(claude) = %q, want nil", got.ID)
	}

	// Explicit valid qoder auth_index returns that exact account.
	if got := h.findQoderAuth(qoderSecond.EnsureIndex()); got == nil || got.ID != qoderSecond.ID {
		t.Fatalf("findQoderAuth(qoderSecond) = %v, want %q", got, qoderSecond.ID)
	}

	// Empty auth_index returns deterministic oldest qoder account.
	if got := h.findQoderAuth(""); got == nil || got.ID != qoderFirst.ID {
		t.Fatalf("findQoderAuth('') = %v, want %q", got, qoderFirst.ID)
	}
}

func TestQoderOpenAPIBaseForAuthValidatesSSRF(t *testing.T) {
	t.Parallel()

	h := &Handler{
		apiCallResolver: staticAPICallResolver{
			"openapi.qoder.sh": {"93.184.216.34"},
			"custom.qoder.sh":  {"93.184.216.35"},
			"internal.local":   {"10.0.0.1"},
		},
	}

	cases := []struct {
		name    string
		baseURL string
		wantErr bool
		want    string
	}{
		{name: "default", baseURL: "", want: "https://openapi.qoder.sh"},
		{name: "valid custom https", baseURL: "https://custom.qoder.sh/", want: "https://custom.qoder.sh"},
		{name: "http rejected", baseURL: "http://custom.qoder.sh", wantErr: true},
		{name: "loopback rejected", baseURL: "https://127.0.0.1:8443", wantErr: true},
		{name: "metadata IP rejected", baseURL: "https://169.254.169.254", wantErr: true},
		{name: "private DNS rejected", baseURL: "https://internal.local", wantErr: true},
		{name: "userinfo rejected", baseURL: "https://user:pass@custom.qoder.sh", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auth := &coreauth.Auth{Provider: "qoder"}
			if tc.baseURL != "" {
				auth.Metadata = map[string]any{"base_url": tc.baseURL}
			}
			got, err := h.qoderOpenAPIBaseForAuth(context.Background(), auth)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("qoderOpenAPIBaseForAuth(%q) = %q, want error", tc.baseURL, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("qoderOpenAPIBaseForAuth(%q) error: %v", tc.baseURL, err)
			}
			if got != tc.want {
				t.Fatalf("qoderOpenAPIBaseForAuth(%q) = %q, want %q", tc.baseURL, got, tc.want)
			}
		})
	}
}

func TestQoderDesktopHeadersMissingTokenDescriptiveError(t *testing.T) {
	t.Parallel()

	h := &Handler{}
	auth := &coreauth.Auth{
		ID:       "qoder:empty",
		Provider: "qoder",
		Metadata: map[string]any{},
	}
	_, err := h.qoderDesktopHeaders(context.Background(), auth)
	if err == nil {
		t.Fatal("expected error when qoder token is missing")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error should not be misleading io.ErrUnexpectedEOF, got %v", err)
	}
}

func TestQoderClaimCampaignEscapesPathAndChecksReadError(t *testing.T) {
	origFactory := qoderCampaignTransportFactory
	t.Cleanup(func() { qoderCampaignTransportFactory = origFactory })

	auth := &coreauth.Auth{
		ID:       "qoder:1",
		Provider: "qoder",
		Metadata: map[string]any{
			"security_oauth_token": "tok-123",
			"machine_token":        "fixture-machine",
			"machine_type":         "fixture-type",
			"uid":                  "uid-1",
		},
	}
	h := &Handler{
		apiCallResolver: staticAPICallResolver{
			"openapi.qoder.sh": {"93.184.216.34"},
		},
	}

	t.Run("escapes campaign id in path", func(t *testing.T) {
		var gotEscapedPath string
		var gotRawQuery string
		qoderCampaignTransportFactory = func(_ *Handler, _ *coreauth.Auth) (http.RoundTripper, bool) {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				gotEscapedPath = req.URL.EscapedPath()
				gotRawQuery = req.URL.RawQuery
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"status":"CLAIMED","replayed":false}`)),
				}, nil
			}), false
		}

		out, err := h.qoderClaimCampaign(context.Background(), auth, "../admin?inject=1")
		if err != nil {
			t.Fatalf("qoderClaimCampaign error: %v", err)
		}
		if gotRawQuery != "" {
			t.Fatalf("unexpected query string injected: %q", gotRawQuery)
		}
		wantPath := "/sash/api/v1/me/campaigns/..%2Fadmin%3Finject=1/claim"
		if gotEscapedPath != wantPath {
			t.Fatalf("escaped path = %q, want %q", gotEscapedPath, wantPath)
		}
		if ok, _ := out["ok"].(bool); !ok {
			t.Fatalf("out[ok] = %v, want true", out["ok"])
		}
	})

	t.Run("returns error on body read failure", func(t *testing.T) {
		qoderCampaignTransportFactory = func(_ *Handler, _ *coreauth.Auth) (http.RoundTripper, bool) {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       failingReadCloser{err: errors.New("connection reset")},
				}, nil
			}), false
		}

		_, err := h.qoderClaimCampaign(context.Background(), auth, "camp-1")
		if err == nil || !strings.Contains(err.Error(), "connection reset") {
			t.Fatalf("err = %v, want connection reset", err)
		}
	})
}

func TestQoderCheckinHandlerRejectsUnknownAuthIndexAndClaimsClaimable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origFactory := qoderCampaignTransportFactory
	t.Cleanup(func() { qoderCampaignTransportFactory = origFactory })

	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "qoder:acct1",
		Provider: "qoder",
		FileName: "qoder-acct1.json",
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

	var claimedPaths []string
	qoderCampaignTransportFactory = func(_ *Handler, _ *coreauth.Auth) (http.RoundTripper, bool) {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && req.URL.Path == qoderCampaignsPath {
				payload := `{"campaigns":[
					{"campaignId":"c-1","claimStatus":"CLAIMABLE","placements":[{"content":{"en":{"title":"Daily"}}}],"benefit":{"kind":"credits","amount":10}},
					{"campaignId":"c-2","claimStatus":"CLAIMED"}
				]}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(payload)),
				}, nil
			}
			if req.Method == http.MethodPost {
				claimedPaths = append(claimedPaths, req.URL.Path)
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

	h := &Handler{
		authManager: manager,
		apiCallResolver: staticAPICallResolver{
			"openapi.qoder.sh": {"93.184.216.34"},
		},
	}

	// Bad auth_index must return 400 and make zero upstream calls.
	recBad := httptest.NewRecorder()
	cBad, _ := gin.CreateTestContext(recBad)
	cBad.Request = httptest.NewRequest(http.MethodPost, "/v0/management/qoder-checkin?auth_index=does-not-exist", nil)
	h.PostQoderCheckin(cBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("bad auth_index status = %d, want 400", recBad.Code)
	}
	if len(claimedPaths) != 0 {
		t.Fatalf("expected 0 claims on bad auth_index, got %v", claimedPaths)
	}

	// Valid auth_index claims only CLAIMABLE campaign.
	recOK := httptest.NewRecorder()
	cOK, _ := gin.CreateTestContext(recOK)
	cOK.Request = httptest.NewRequest(http.MethodPost, "/v0/management/qoder-checkin?auth_index="+auth.EnsureIndex(), nil)
	h.PostQoderCheckin(cOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recOK.Code, recOK.Body.String())
	}
	if len(claimedPaths) != 1 || claimedPaths[0] != "/sash/api/v1/me/campaigns/c-1/claim" {
		t.Fatalf("claimedPaths = %v, want [/sash/api/v1/me/campaigns/c-1/claim]", claimedPaths)
	}
	var resp map[string]any
	if err := json.Unmarshal(recOK.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	results, _ := resp["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results len = %d, want 1", len(results))
	}
}
