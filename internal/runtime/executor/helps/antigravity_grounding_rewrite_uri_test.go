package helps

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

func TestResolveAntigravityGroundingURLsWithTokenUsesRewriteURI(t *testing.T) {
	t.Parallel()

	const (
		redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/helps-token"
		resolvedURL = "https://resolved.example.com/spec"
		baseURL     = "https://daily-cloudcode-pa.googleapis.com"
		accessToken = "ya29.helps-grounding-token"
	)

	var rewriteCalls atomic.Int32
	var sawMethod, sawPath, sawAuth, sawContentType, sawUA, sawOriginalURI string
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Path != AntigravityRewriteURIPath {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.String())
			return nil, http.ErrAbortHandler
		}
		rewriteCalls.Add(1)
		body, _ := io.ReadAll(req.Body)
		sawMethod = req.Method
		sawPath = req.URL.Path
		sawAuth = req.Header.Get("Authorization")
		sawContentType = req.Header.Get("Content-Type")
		sawUA = req.Header.Get("User-Agent")
		sawOriginalURI = gjson.GetBytes(body, "originalUri").String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"redirectUri":"` + resolvedURL + `"}`)),
		}, nil
	}))

	// Two chunks share the redirect URL: the resolver must dedupe to one call,
	// and a non-Vertex URL must be left untouched.
	input := []byte(`{
		"response": {
			"candidates": [{
				"groundingMetadata": {
					"groundingChunks": [
						{"web": {"uri": "` + redirectURL + `", "title": "Spec 1"}},
						{"web": {"uri": "` + redirectURL + `", "title": "Spec Duplicate"}},
						{"web": {"uri": "https://direct.example/keep", "title": "Direct"}}
					]
				}
			}]
		}
	}`)

	auth := &cliproxyauth.Auth{ID: "helps-rewrite-uri", Provider: "antigravity"}
	output := ResolveAntigravityGroundingURLsWithToken(ctx, nil, auth, baseURL, accessToken, input)

	if got := rewriteCalls.Load(); got != 1 {
		t.Fatalf("rewriteUri calls = %d, want 1 (deduplicated)", got)
	}
	if sawMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", sawMethod)
	}
	if sawPath != AntigravityRewriteURIPath {
		t.Fatalf("path = %q, want %q", sawPath, AntigravityRewriteURIPath)
	}
	if sawAuth != "Bearer "+accessToken {
		t.Fatalf("Authorization = %q, want Bearer %s", sawAuth, accessToken)
	}
	if sawContentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", sawContentType)
	}
	if !strings.HasPrefix(sawUA, "antigravity/") || strings.Contains(sawUA, "Go-http-client") {
		t.Fatalf("User-Agent = %q, want antigravity/... without Go-http-client", sawUA)
	}
	if sawOriginalURI != redirectURL {
		t.Fatalf("originalUri = %q, want %q", sawOriginalURI, redirectURL)
	}
	for _, idx := range []string{"0", "1"} {
		if got := gjson.GetBytes(output, "response.candidates.0.groundingMetadata.groundingChunks."+idx+".web.uri").String(); got != resolvedURL {
			t.Fatalf("chunk %s uri = %q, want %q", idx, got, resolvedURL)
		}
	}
	if got := gjson.GetBytes(output, "response.candidates.0.groundingMetadata.groundingChunks.2.web.uri").String(); got != "https://direct.example/keep" {
		t.Fatalf("non-vertex uri = %q, want unchanged", got)
	}
}

func TestResolveAntigravityGroundingURLsWithTokenFallsBackWhenRewriteURIFails(t *testing.T) {
	t.Parallel()

	const (
		redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/fallback-token"
		resolvedURL = "https://fallback.example.com/page"
		baseURL     = "https://daily-cloudcode-pa.googleapis.com"
		accessToken = "ya29.fallback-token"
	)

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && req.URL.Path == AntigravityRewriteURIPath {
			// A non-2xx rewriteUri answer must degrade to the original URL.
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{"error":"boom"}`)),
			}, nil
		}
		t.Errorf("unexpected request: %s %s", req.Method, req.URL.String())
		return nil, http.ErrAbortHandler
	}))

	input := []byte(`{"response":{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":"` + redirectURL + `"}}]}}]}}`)
	output := ResolveAntigravityGroundingURLsWithToken(ctx, nil, &cliproxyauth.Auth{ID: "fallback"}, baseURL, accessToken, input)
	if got := gjson.GetBytes(output, "response.candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != redirectURL {
		t.Fatalf("uri = %q, want original %q", got, redirectURL)
	}

	// Without token/baseURL the resolver must use the unauthenticated HEAD probe.
	probeCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodHead {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.String())
			return nil, http.ErrAbortHandler
		}
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{resolvedURL}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	}))
	probeOut := ResolveAntigravityGroundingURLsWithToken(probeCtx, nil, &cliproxyauth.Auth{ID: "probe"}, "", "", input)
	if got := gjson.GetBytes(probeOut, "response.candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedURL {
		t.Fatalf("probe uri = %q, want %q", got, resolvedURL)
	}
}

func TestResolveAntigravityGroundingURLViaRewriteURIConsumesPaceBudget(t *testing.T) {
	// A rewriteUri call is a real upstream request, so it must consume the
	// credential's pacing budget instead of slipping past antigravity.rate-limit.rpm.
	const id = "helps-pace-grounding"
	cfg := &config.Config{}
	cfg.Antigravity.RateLimit.RPM = 60

	// Drain the shared burst (rpm/6 = 10 tokens).
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		if err := AcquireAntigravityPace(ctx, id, 60); err != nil {
			t.Fatalf("burst token %d unexpectedly failed: %v", i, err)
		}
	}

	// The next paced grounding call cannot get a token, so it must give up and
	// return the original URL rather than blocking or erroring upstream.
	deadlineCtx, cancel := context.WithCancel(context.Background())
	cancel()
	const redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/pace-token"
	if got := resolveAntigravityGroundingURLViaRewriteURI(deadlineCtx, cfg, &cliproxyauth.Auth{ID: id}, "https://daily-cloudcode-pa.googleapis.com", "ya29.token", redirectURL); got != redirectURL {
		t.Fatalf("uri = %q, want original %q when pacing denies the call", got, redirectURL)
	}
}
