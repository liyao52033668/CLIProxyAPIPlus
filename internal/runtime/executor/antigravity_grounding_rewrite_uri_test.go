package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// TestAntigravityExecutorResolveWebSearchGroundingURLsUsesAuthenticatedRewriteURI
// pins the executor-side plumbing: the generation path must hand the base URL
// and the credential's access token to the grounding resolver so the
// authenticated v1internal:rewriteUri call is used instead of the weaker
// unauthenticated HEAD probe.
func TestAntigravityExecutorResolveWebSearchGroundingURLsUsesAuthenticatedRewriteURI(t *testing.T) {
	const (
		redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/exec-e2e-token"
		resolvedURL = "https://resolved.example.com/antigravity-grounding"
		baseURL     = "https://daily-cloudcode-pa.googleapis.com"
		accessToken = "ya29.exec-grounding-token"
	)

	var rewriteCalls atomic.Int32
	var sawAuth, sawUA, sawPath, sawOriginalURI string
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && req.URL.Path == helps.AntigravityRewriteURIPath {
			rewriteCalls.Add(1)
			body, _ := io.ReadAll(req.Body)
			sawAuth = req.Header.Get("Authorization")
			sawUA = req.Header.Get("User-Agent")
			sawPath = req.URL.Path
			sawOriginalURI = gjson.GetBytes(body, "originalUri").String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"redirectUri":"` + resolvedURL + `"}`)),
			}, nil
		}
		t.Errorf("unexpected upstream request: %s %s", req.Method, req.URL.String())
		return nil, http.ErrAbortHandler
	}))

	exec := NewAntigravityExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{ID: "auth-grounding-e2e", Provider: "antigravity"}
	originalReq := []byte(`{"model":"gemini-3-pro-high","tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	translatedReq := []byte(`{"request":{"tools":[{"googleSearch":{}}]}}`)
	upstreamResp := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Cited answer"}]},"groundingMetadata":{"groundingChunks":[{"web":{"uri":"` + redirectURL + `","title":"Example"}}]}}]}}`)

	out := exec.resolveWebSearchGroundingURLs(ctx, auth, baseURL, accessToken, sdktranslator.FormatClaude, originalReq, translatedReq, upstreamResp)
	if got := rewriteCalls.Load(); got != 1 {
		t.Fatalf("rewriteUri calls = %d, want 1", got)
	}
	if sawPath != helps.AntigravityRewriteURIPath {
		t.Fatalf("path = %q, want %q", sawPath, helps.AntigravityRewriteURIPath)
	}
	if sawAuth != "Bearer "+accessToken {
		t.Fatalf("Authorization = %q, want Bearer %s", sawAuth, accessToken)
	}
	if !strings.HasPrefix(sawUA, "antigravity/") {
		t.Fatalf("User-Agent = %q, want antigravity/...", sawUA)
	}
	if sawOriginalURI != redirectURL {
		t.Fatalf("originalUri = %q, want %q", sawOriginalURI, redirectURL)
	}
	if got := gjson.GetBytes(out, "response.candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedURL {
		t.Fatalf("resolved uri = %q, want %q", got, resolvedURL)
	}
}
