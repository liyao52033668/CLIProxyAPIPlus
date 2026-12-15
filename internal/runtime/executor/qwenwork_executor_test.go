package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qwenworkauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qwenwork"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v7/internal/thinking/provider/qwenwork"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func allowQwenworkLoopbackForTest(t *testing.T) {
	t.Helper()
	origOrigin := qwenworkValidateOrigin
	origBase := qwenworkValidateBaseURL
	qwenworkValidateOrigin = func(raw string) (string, error) {
		return strings.TrimRight(strings.TrimSpace(raw), "/"), nil
	}
	qwenworkValidateBaseURL = func(raw string) (string, error) {
		return strings.TrimRight(strings.TrimSpace(raw), "/"), nil
	}
	t.Cleanup(func() {
		qwenworkValidateOrigin = origOrigin
		qwenworkValidateBaseURL = origBase
		qwenworkSessionMu.Lock()
		qwenworkSessionCache = map[string]*qwenworkSession{}
		qwenworkSessionMu.Unlock()
	})
}

func TestQwenworkPrepareRequestSetsBearer(t *testing.T) {
	e := NewQwenworkExecutor(&config.Config{})
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid", nil)
	if err := e.PrepareRequest(req, &cliproxyauth.Auth{
		Metadata: map[string]any{"token": "login-token"},
	}); err != nil {
		t.Fatalf("PrepareRequest returned error: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer login-token" {
		t.Fatalf("unexpected Authorization header %q", got)
	}
}

func TestQwenworkNormalizeResponseModel(t *testing.T) {
	payload := []byte(`{"model":"qwenwork/flash","choices":[]}`)
	out := qwenworkNormalizeResponseModel(payload, "flash")
	if got := gjson.GetBytes(out, "model").String(); got != "flash" {
		t.Fatalf("model = %q, want flash", got)
	}
	line := []byte("data: {\"model\":\"qwenwork/flash\",\"choices\":[]}\n")
	outLine := qwenworkNormalizeSSELineResponseModel(line, "flash")
	if got := gjson.GetBytes(bytes.TrimSpace(bytes.TrimPrefix(outLine, []byte("data: "))), "model").String(); got != "flash" {
		t.Fatalf("stream model = %q, want flash", got)
	}
	done := []byte("data: [DONE]\n")
	if got := qwenworkNormalizeSSELineResponseModel(done, "flash"); !bytes.Equal(got, done) {
		t.Fatalf("terminal event rewritten: %q", got)
	}
}

func TestQwenworkModelsCatalog(t *testing.T) {
	models := registry.GetQwenworkModels()
	if len(models) != 14 {
		t.Fatalf("model count = %d, want 14", len(models))
	}
	for _, model := range models {
		if model.Type != "qwenwork" || model.OwnedBy != "qwenwork" {
			t.Fatalf("model %q has unexpected provider metadata: %+v", model.ID, model)
		}
		if model.Thinking == nil || len(model.Thinking.Levels) != 6 {
			t.Fatalf("model %q missing reasoning levels", model.ID)
		}
	}
	if !registry.IsKnownQwenworkModel("qwenwork/flash") || !registry.IsKnownQwenworkModel("flash") {
		t.Fatal("known model lookup failed")
	}
	if registry.IsKnownQwenworkModel("not-a-model") {
		t.Fatal("unknown model reported as known")
	}
	if got := registry.CleanQwenworkModelName("QwenWork/glm-5.4"); got != "glm-5.4" {
		t.Fatalf("clean model = %q, want glm-5.4", got)
	}
	if len(registry.GetStaticModelDefinitionsByChannel("qwenwork")) != 14 {
		t.Fatal("qwenwork channel did not resolve the catalog")
	}
}

func TestQwenworkPreparePayloadStripsProviderPrefixBeforeThinking(t *testing.T) {
	e := NewQwenworkExecutor(&config.Config{})
	req := cliproxyexecutor.Request{
		Model:   "qwenwork/flash(high)",
		Payload: []byte(`{"model":"qwenwork/flash","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")}
	payload, err := e.preparePayload(req, opts, false)
	if err != nil {
		t.Fatalf("preparePayload: %v", err)
	}
	if got := gjson.GetBytes(payload, "model").String(); got != "flash" {
		t.Fatalf("upstream model = %q, want flash", got)
	}
	if got := gjson.GetBytes(payload, "reasoning_effort").String(); got != "high" {
		t.Fatalf("reasoning_effort = %q, want high (suffix override)", got)
	}

	// Prefixed catalog model with an unsupported reasoning level must be validated/rejected
	// instead of being treated as a user-defined model.
	badReq := cliproxyexecutor.Request{
		Model:   "qwenwork/flash(bogus-level)",
		Payload: []byte(`{"model":"qwenwork/flash","messages":[{"role":"user","content":"hi"}]}`),
	}
	badPayload, err := e.preparePayload(badReq, opts, false)
	if err == nil && gjson.GetBytes(badPayload, "reasoning_effort").String() == "bogus-level" {
		t.Fatalf("prefixed catalog model bypassed thinking validation: %s", badPayload)
	}
}

func TestQwenworkExecuteExchangesTicketAndSendsSessionBearer(t *testing.T) {
	allowQwenworkLoopbackForTest(t)

	var gotSessionAuth, gotChatAuth string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/desktop-sessions":
			gotSessionAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "sk-mm-ticket-1",
				"base_url":      server.URL,
				"expires_at_ms": time.Now().Add(time.Hour).UnixMilli(),
			})
		case "/v1/chat/completions":
			gotChatAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chat-1","model":"upstream-flash","choices":[{"index":0,"message":{"role":"assistant","content":"<think>step</think>hello"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	e := NewQwenworkExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "qwenwork-exec-1",
		Provider: qwenworkauth.ProviderID,
		Metadata: map[string]any{"token": "login-token-exec", "origin": server.URL},
	}
	req := cliproxyexecutor.Request{
		Model:   "qwenwork/flash",
		Payload: []byte(`{"model":"qwenwork/flash","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")}
	resp, err := e.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if gotSessionAuth != "Bearer login-token-exec" {
		t.Fatalf("desktop-sessions auth = %q, want login token", gotSessionAuth)
	}
	if gotChatAuth != "Bearer sk-mm-ticket-1" {
		t.Fatalf("chat completions auth = %q, want MaaS ticket Bearer sk-mm-ticket-1", gotChatAuth)
	}
	if got := gjson.GetBytes(resp.Payload, "model").String(); got != "flash" {
		t.Fatalf("response model = %q, want cleaned flash", got)
	}
	if got := gjson.GetBytes(resp.Payload, "choices.0.message.content").String(); got != "hello" {
		t.Fatalf("content = %q, want hello", got)
	}
	if got := gjson.GetBytes(resp.Payload, "choices.0.message.reasoning_content").String(); got != "step" {
		t.Fatalf("reasoning_content = %q, want step", got)
	}
}

func TestQwenworkExecuteStreamSendsSessionBearerAndFiltersThoughts(t *testing.T) {
	allowQwenworkLoopbackForTest(t)

	var gotChatAuth string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/desktop-sessions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "sk-mm-stream-ticket",
				"base_url":      server.URL,
				"expires_at_ms": time.Now().Add(time.Hour).UnixMilli(),
			})
		case "/v1/chat/completions":
			gotChatAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w,
				"data: {\"id\":\"s1\",\"model\":\"upstream-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"<thi\"}}]}\n\n"+
					"data: {\"id\":\"s1\",\"model\":\"upstream-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"nk>plan</think>hi\"}}]}\n\n"+
					"data: [DONE]\n\n",
			)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	e := NewQwenworkExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "qwenwork-stream-1",
		Provider: qwenworkauth.ProviderID,
		Metadata: map[string]any{"token": "login-token-stream", "origin": server.URL},
	}
	req := cliproxyexecutor.Request{
		Model:   "qwenwork/flash",
		Payload: []byte(`{"model":"qwenwork/flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")}
	res, err := e.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream returned error: %v", err)
	}
	var payloads []string
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		payloads = append(payloads, string(chunk.Payload))
	}
	if gotChatAuth != "Bearer sk-mm-stream-ticket" {
		t.Fatalf("stream chat auth = %q, want Bearer sk-mm-stream-ticket", gotChatAuth)
	}
	joined := strings.Join(payloads, "\n")
	if !strings.Contains(joined, `"reasoning_content":"plan"`) || !strings.Contains(joined, `"content":"hi"`) {
		t.Fatalf("unexpected stream output: %s", joined)
	}
	if !strings.Contains(joined, `"model":"flash"`) {
		t.Fatalf("expected cleaned model flash in stream output: %s", joined)
	}
}

func TestQwenworkDoChatRetriesOn401And403(t *testing.T) {
	for _, rejectCode := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprintf("status_%d", rejectCode), func(t *testing.T) {
			allowQwenworkLoopbackForTest(t)

			var sessionCalls, chatCalls atomic.Int32
			var seenChatAuths []string
			var mu sync.Mutex
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/desktop-sessions":
					n := sessionCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token":  fmt.Sprintf("sk-mm-ticket-%d", n),
						"base_url":      server.URL,
						"expires_at_ms": time.Now().Add(time.Hour).UnixMilli(),
					})
				case "/v1/chat/completions":
					n := chatCalls.Add(1)
					mu.Lock()
					seenChatAuths = append(seenChatAuths, r.Header.Get("Authorization"))
					mu.Unlock()
					if n == 1 {
						w.WriteHeader(rejectCode)
						_, _ = w.Write([]byte(`{"error":"ticket revoked"}`))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"ok","model":"flash","choices":[{"index":0,"message":{"role":"assistant","content":"recovered"}}]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			e := NewQwenworkExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:       fmt.Sprintf("qwenwork-retry-%d", rejectCode),
				Provider: qwenworkauth.ProviderID,
				Metadata: map[string]any{"token": fmt.Sprintf("login-token-retry-%d", rejectCode), "origin": server.URL},
			}
			req := cliproxyexecutor.Request{
				Model:   "flash",
				Payload: []byte(`{"model":"flash","messages":[{"role":"user","content":"hi"}]}`),
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")}
			resp, err := e.Execute(context.Background(), auth, req, opts)
			if err != nil {
				t.Fatalf("Execute failed after retry: %v", err)
			}
			if sessionCalls.Load() != 2 || chatCalls.Load() != 2 {
				t.Fatalf("sessionCalls=%d chatCalls=%d, want 2 and 2", sessionCalls.Load(), chatCalls.Load())
			}
			if len(seenChatAuths) != 2 || seenChatAuths[0] != "Bearer sk-mm-ticket-1" || seenChatAuths[1] != "Bearer sk-mm-ticket-2" {
				t.Fatalf("unexpected chat auth headers: %v", seenChatAuths)
			}
			if got := gjson.GetBytes(resp.Payload, "choices.0.message.content").String(); got != "recovered" {
				t.Fatalf("content = %q, want recovered", got)
			}
		})
	}
}

func TestQwenworkEnsureSessionSingleflightAndPrunesExpired(t *testing.T) {
	allowQwenworkLoopbackForTest(t)

	// Seed an expired cache entry to verify write-time eviction.
	qwenworkSessionMu.Lock()
	qwenworkSessionCache["stale-key"] = &qwenworkSession{
		AccessToken: "old",
		BaseURL:     "https://stale.invalid",
		ExpiresAt:   time.Now().Add(-10 * time.Minute),
	}
	qwenworkSessionMu.Unlock()

	var mintCalls atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mintCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "sk-mm-shared",
			"base_url":      server.URL,
			"expires_at_ms": time.Now().Add(time.Hour).UnixMilli(),
		})
	}))
	defer server.Close()

	e := NewQwenworkExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{ID: "sf-1", Provider: qwenworkauth.ProviderID}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess, err := e.ensureSession(context.Background(), auth, "shared-token", server.URL)
			if err != nil {
				errs <- err
				return
			}
			if sess.AccessToken != "sk-mm-shared" {
				errs <- fmt.Errorf("unexpected token %q", sess.AccessToken)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ensureSession error: %v", err)
	}
	if mintCalls.Load() != 1 {
		t.Fatalf("mintCalls = %d, want 1 (singleflight)", mintCalls.Load())
	}
	qwenworkSessionMu.Lock()
	_, stillHasStale := qwenworkSessionCache["stale-key"]
	qwenworkSessionMu.Unlock()
	if stillHasStale {
		t.Fatal("expired session cache entry was not pruned on write")
	}
}

func TestQwenworkRefreshErrorClassification(t *testing.T) {
	allowQwenworkLoopbackForTest(t)

	var statusCode atomic.Int32
	var respBody atomic.Value
	respBody.Store("error")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(statusCode.Load()))
		_, _ = w.Write([]byte(respBody.Load().(string)))
	}))
	defer server.Close()

	e := NewQwenworkExecutor(&config.Config{})
	makeAuth := func() *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       "qwenwork-ref",
			Provider: qwenworkauth.ProviderID,
			Metadata: map[string]any{
				"token":         "old-token",
				"refresh_token": "rt-1",
				"origin":        server.URL,
			},
		}
	}

	// 1. context.Canceled must stay unwrapped (not wrapped as 401 statusErr).
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := e.Refresh(ctxCancel, makeAuth())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 2. Upstream 503 must preserve 503 (never 401).
	statusCode.Store(http.StatusServiceUnavailable)
	respBody.Store("service unavailable")
	_, err = e.Refresh(context.Background(), makeAuth())
	var se statusErr
	if !errors.As(err, &se) || se.code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 statusErr, got %T %v", err, err)
	}

	// 3. Upstream 401 returns 401 statusErr.
	statusCode.Store(http.StatusUnauthorized)
	respBody.Store("unauthorized")
	_, err = e.Refresh(context.Background(), makeAuth())
	if !errors.As(err, &se) || se.code != http.StatusUnauthorized {
		t.Fatalf("expected 401 statusErr, got %T %v", err, err)
	}

	// 4. Upstream 400 with invalid_grant returns 401 statusErr.
	statusCode.Store(http.StatusBadRequest)
	respBody.Store(`{"error":"invalid_grant"}`)
	_, err = e.Refresh(context.Background(), makeAuth())
	if !errors.As(err, &se) || se.code != http.StatusUnauthorized {
		t.Fatalf("expected 401 statusErr on invalid_grant, got %T %v", err, err)
	}

	// 5. Upstream 200 rotates token and evicts old cached session.
	qwenworkSessionMu.Lock()
	qwenworkSessionCache[qwenworkSessionKey("old-token")] = &qwenworkSession{
		AccessToken: "old-ticket",
		BaseURL:     server.URL,
		ExpiresAt:   time.Now().Add(time.Hour),
	}
	qwenworkSessionMu.Unlock()

	statusCode.Store(http.StatusOK)
	respBody.Store(`{"token":"new-token","refresh_token":"rt-2","expires_at":"2027-01-01T00:00:00Z","refresh_token_expires_at":"2027-02-01T00:00:00Z"}`)
	updated, err := e.Refresh(context.Background(), makeAuth())
	if err != nil {
		t.Fatalf("Refresh 200 failed: %v", err)
	}
	if updated.Metadata["token"] != "new-token" {
		t.Fatalf("token = %v, want new-token", updated.Metadata["token"])
	}
	qwenworkSessionMu.Lock()
	_, oldStillCached := qwenworkSessionCache[qwenworkSessionKey("old-token")]
	qwenworkSessionMu.Unlock()
	if oldStillCached {
		t.Fatal("expected Refresh to invalidate old token's cached session")
	}
}

func TestQwenworkSSRFBlocksPrivateOriginAndSessionBaseURL(t *testing.T) {
	e := NewQwenworkExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "qwenwork-ssrf-origin",
		Provider: qwenworkauth.ProviderID,
		Metadata: map[string]any{"token": "tok", "origin": "http://127.0.0.1:9999"},
	}
	req := cliproxyexecutor.Request{
		Model:   "flash",
		Payload: []byte(`{"model":"flash","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")}
	if _, err := e.Execute(context.Background(), auth, req, opts); err == nil {
		t.Fatal("expected Execute to reject unsafe origin")
	}

	// Allow origin for test server, keep strict base_url validator to ensure
	// /api/desktop-sessions cannot redirect chat traffic to a loopback/private host.
	origOrigin := qwenworkValidateOrigin
	qwenworkValidateOrigin = func(raw string) (string, error) {
		return strings.TrimRight(strings.TrimSpace(raw), "/"), nil
	}
	t.Cleanup(func() {
		qwenworkValidateOrigin = origOrigin
		qwenworkSessionMu.Lock()
		qwenworkSessionCache = map[string]*qwenworkSession{}
		qwenworkSessionMu.Unlock()
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "sk-mm-bad",
			"base_url":      "https://169.254.169.254",
			"expires_at_ms": time.Now().Add(time.Hour).UnixMilli(),
		})
	}))
	defer server.Close()

	auth2 := &cliproxyauth.Auth{
		ID:       "qwenwork-ssrf-base",
		Provider: qwenworkauth.ProviderID,
		Metadata: map[string]any{"token": "tok-ssrf-base", "origin": server.URL},
	}
	if _, err := e.Execute(context.Background(), auth2, req, opts); err == nil || !strings.Contains(err.Error(), "disallowed base_url") {
		t.Fatalf("expected disallowed base_url error, got %v", err)
	}
}

func TestQwenworkFilterCompletionThoughtsIntegration(t *testing.T) {
	payload := []byte(`{"model":"qwenwork/flash","choices":[{"message":{"content":"<think>reason</think>answer"}}]}`)
	out, err := helps.QwenworkFilterCompletionThoughts(payload)
	if err != nil {
		t.Fatalf("QwenworkFilterCompletionThoughts: %v", err)
	}
	if got := gjson.GetBytes(out, "choices.0.message.content").String(); got != "answer" {
		t.Fatalf("content = %q, want answer", got)
	}
	if got := gjson.GetBytes(out, "choices.0.message.reasoning_content").String(); got != "reason" {
		t.Fatalf("reasoning_content = %q, want reason", got)
	}
}
