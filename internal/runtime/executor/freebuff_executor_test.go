package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// testFreebuffToken is a placeholder credential used only to key in-memory
// credential states; it is never sent to a real upstream.
const testFreebuffToken = "key-freebuff-placeholder"

// Fixture tokens for OAuth credential-file metadata resolution, following the
// same placeholder convention as testFreebuffToken.
const (
	testFreebuffMetadataToken = "freebuff-oauth-fixture-token"
	testFreebuffMirrorBase    = "https://freebuff-fixture.example"
)

// freebuffTestAuth builds an auth pointing at the given base URL.
func freebuffTestAuth(baseURL string, attributes map[string]string) *cliproxyauth.Auth {
	merged := map[string]string{cliproxyauth.AttributeAPIKey: testFreebuffToken}
	if baseURL != "" {
		merged["base_url"] = baseURL
	}
	maps.Copy(merged, attributes)
	return &cliproxyauth.Auth{ID: "freebuff-test", Attributes: merged}
}

func TestBuildFreebuffPayloadAddsLifecycleMetadataAndBuffyMarker(t *testing.T) {
	payload, err := buildFreebuffPayload([]byte(`{
		"model":"alias",
		"messages":[{"role":"user","content":"hello"}],
		"runId":"caller-top",
		"cost_mode":"paid",
		"codebuff_metadata":{"run_id":"caller","cost_mode":"paid"}
	}`), "deepseek/deepseek-v4-flash", "run-1", "instance-1", "client-1")
	if err != nil {
		t.Fatalf("buildFreebuffPayload() error = %v", err)
	}
	body := string(payload)
	for _, expected := range []string{
		`"model":"deepseek/deepseek-v4-flash"`,
		`"stream":true`,
		`"include_usage":true`,
		`"provider":{"data_collection":"deny"}`,
		`"stop":["\"cb_easp\""]`,
		`"run_id":"run-1"`,
		`"client_id":"client-1"`,
		`"trace_session_id"`,
		`"cost_mode":"free"`,
		`"freebuff_instance_id":"instance-1"`,
		freebuffMarker,
		`"cache_control":{"type":"ephemeral"}`,
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("payload missing %q: %s", expected, body)
		}
	}
	if strings.Contains(body, `"run_id":"caller"`) || strings.Contains(body, `"cost_mode":"paid"`) {
		t.Fatalf("caller metadata was not replaced: %s", body)
	}
	for _, legacy := range []string{`"llm_step_number"`, `"n":"`} {
		if strings.Contains(body, legacy) {
			t.Fatalf("payload contains legacy metadata %s: %s", legacy, body)
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if _, exists := decoded["runId"]; exists {
		t.Fatalf("caller top-level runId survived: %s", body)
	}
	if _, exists := decoded["cost_mode"]; exists {
		t.Fatalf("caller top-level cost_mode survived: %s", body)
	}
}

func TestBuildFreebuffPayloadKeepsClientStop(t *testing.T) {
	payload, err := buildFreebuffPayload([]byte(`{
		"model":"m",
		"messages":[{"role":"user","content":"hello"}],
		"stop":["END"]
	}`), "m", "run-1", "instance-1", "client-1")
	if err != nil {
		t.Fatalf("buildFreebuffPayload() error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	stop, ok := decoded["stop"].([]any)
	if !ok || len(stop) != 1 || stop[0] != "END" {
		t.Fatalf("stop = %#v, want client value preserved", decoded["stop"])
	}
}

func TestConsumeFreebuffSSENormalizesReasoningAndKeepsToolFragments(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chat-1","choices":[{"index":0,"delta":{"role":"assistant","reasoning":"think"}}]}`,
		"",
		`data: {"id":"chat-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-","type":"function","function":{"name":"look","arguments":"{\"q\":\""}}]}}]}`,
		"",
		`data: {"id":"chat-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"1","function":{"name":"up","arguments":"x\"}"}}]},"finish_reason":"tool-calls"}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	var chunks []map[string]any
	var rawEvents [][]byte
	if err := consumeFreebuffSSE(strings.NewReader(stream), func(raw []byte, chunk map[string]any) error {
		rawEvents = append(rawEvents, raw)
		chunks = append(chunks, chunk)
		return nil
	}); err != nil {
		t.Fatalf("consumeFreebuffSSE() error = %v", err)
	}
	if len(chunks) != 4 || chunks[3] != nil || string(rawEvents[3]) != "data: [DONE]" {
		t.Fatalf("callbacks = %d, final chunk = %#v, final raw = %q", len(chunks), chunks[len(chunks)-1], rawEvents[len(rawEvents)-1])
	}
	delta := chunks[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if delta["reasoning_content"] != "think" {
		t.Fatalf("reasoning_content = %#v", delta["reasoning_content"])
	}
	acc := newFreebuffAccumulator()
	for _, chunk := range chunks[:3] {
		acc.add(chunk)
	}
	body := string(acc.response("deepseek/deepseek-v4-flash"))
	for _, expected := range []string{`"reasoning_content":"think"`, `"id":"call-1"`, `"name":"lookup"`, `"arguments":"{\"q\":\"x\"}"`, `"finish_reason":"tool_calls"`} {
		if !strings.Contains(body, expected) {
			t.Fatalf("aggregated response missing %q: %s", expected, body)
		}
	}
}

func TestFreebuffSessionGoneReadmits(t *testing.T) {
	var gets, posts int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			gets++
			w.WriteHeader(http.StatusGone)
		case http.MethodPost:
			posts++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "deepseek/deepseek-v4-flash", "instanceId": "instance-2",
			})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	session, err := executor.ensureSession(t.Context(), auth, state, "deepseek/deepseek-v4-flash")
	if err != nil {
		t.Fatalf("ensureSession() error = %v", err)
	}
	if session.instanceID != "instance-2" || gets != 1 || posts != 1 {
		t.Fatalf("session = %#v, gets = %d, posts = %d", session, gets, posts)
	}
}

func TestFreebuffSessionAdmissionRejectsInvalidPostState(t *testing.T) {
	tests := []struct {
		name   string
		status string
		model  string
	}{
		{name: "inactive", status: "none", model: "model-a"},
		{name: "ended", status: "ended", model: "model-a"},
		{name: "model locked", status: "model_locked", model: "model-a"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"status":"none"}`)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": test.status, "model": test.model, "instanceId": "invalid-instance",
				})
			}))
			defer server.Close()

			executor := NewFreebuffExecutor(&config.Config{})
			auth := freebuffTestAuth(server.URL, map[string]string{
				cliproxyauth.AttributeAPIKey: testFreebuffToken + "-" + test.name,
			})
			state := executor.stateFor(auth)
			if _, err := executor.ensureSession(t.Context(), auth, state, "model-a"); err == nil {
				t.Fatal("ensureSession error = nil, want invalid admission error")
			}
			if state.session != nil {
				t.Fatalf("invalid session cached: %#v", state.session)
			}
		})
	}
}

func TestFreebuffCachedSessionRefreshErrorIsNotRetriedUnscoped(t *testing.T) {
	var gets, posts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			gets++
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		case http.MethodPost:
			posts++
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	state.session = &freebuffSession{model: "model-a", instanceID: "instance-a"}
	_, err := executor.ensureSession(t.Context(), auth, state, "model-a")
	if err == nil {
		t.Fatal("ensureSession error = nil, want refresh error")
	}
	if gets != 1 || posts != 0 {
		t.Fatalf("gets = %d, posts = %d, want 1 and 0", gets, posts)
	}
}

func TestFreebuffCachedSessionModelSwitchDeletesBeforeAdmission(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		switch r.Method {
		case http.MethodDelete:
			if got := r.Header.Get("x-freebuff-instance-id"); got != "instance-a" {
				t.Fatalf("DELETE instance = %q, want instance-a", got)
			}
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "model-b", "instanceId": "instance-b",
			})
		default:
			http.Error(w, `{"error":"unexpected GET"}`, http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	state.session = &freebuffSession{model: "model-a", instanceID: "instance-a"}
	session, err := executor.ensureSession(t.Context(), auth, state, "model-b")
	if err != nil {
		t.Fatalf("ensureSession error = %v", err)
	}
	if session.instanceID != "instance-b" {
		t.Fatalf("session = %#v, want instance-b", session)
	}
	if got := strings.Join(methods, ","); got != "DELETE,POST" {
		t.Fatalf("methods = %s, want DELETE,POST", got)
	}
}

func TestFreebuffExecutorsShareCredentialStateAcrossReplacement(t *testing.T) {
	auth := freebuffTestAuth("", nil)
	first := NewFreebuffExecutor(&config.Config{})
	second := NewFreebuffExecutor(&config.Config{})
	if first.stateFor(auth) != second.stateFor(auth) {
		t.Fatal("replacement executor created an independent credential lease")
	}
}

func TestReadFreebuffBodyTruncates(t *testing.T) {
	got, err := readFreebuffBody(strings.NewReader("0123456789"), 4)
	if err != nil {
		t.Fatalf("readFreebuffBody() error = %v", err)
	}
	if string(got) != "0123...[truncated]" {
		t.Fatalf("readFreebuffBody() = %q", got)
	}
}

func TestFreebuffErrorMessageRedactsSecretsButSurfacesGuidance(t *testing.T) {
	body := []byte(`{"error":{"code":"session_expired","message":"session no longer valid"},"api_key":"sk-secret"}`)
	message := freebuffErrorMessage(body, "sk-secret")
	if message != "freebuff: upstream error session_expired: session no longer valid" {
		t.Fatalf("message = %q", message)
	}
	if strings.Contains(message, "sk-secret") {
		t.Fatalf("message leaked the API key: %q", message)
	}
}

func TestFreebuffErrorMessageSurfacesAccountSuspendedGuidance(t *testing.T) {
	body := []byte(`{"error":"account_suspended","message":"Your account has been suspended for using a third-party client or proxy to access Freebuff.","key":"sk-secret"}`)
	message := freebuffErrorMessage(body, "sk-secret")
	if !strings.Contains(message, "freebuff: upstream error account_suspended: Your account has been suspended") {
		t.Fatalf("message = %q", message)
	}
	if strings.Contains(message, "sk-secret") {
		t.Fatalf("message leaked the API key: %q", message)
	}
}

func TestFreebuffErrorMessageShowsRedactedSnippetWhenCodeMissing(t *testing.T) {
	body := []byte("{\"message\":\"max_tokens too large: 128000\",\"key\":\"sk-secret-key\"}")
	message := freebuffErrorMessage(body, "sk-secret-key")
	if !strings.Contains(message, "freebuff: upstream request failed:") {
		t.Fatalf("message = %q", message)
	}
	if !strings.Contains(message, "max_tokens too large: 128000") {
		t.Fatalf("message dropped upstream detail: %q", message)
	}
	if strings.Contains(message, "sk-secret-key") {
		t.Fatalf("message leaked the API key: %q", message)
	}
	if !strings.Contains(message, "[redacted]") {
		t.Fatalf("message missing redaction marker: %q", message)
	}
}

func TestFreebuffBodySnippetCapsAndCompacts(t *testing.T) {
	long := strings.Repeat("x", freebuffErrorSnippetMax+50)
	snippet := freebuffBodySnippet([]byte(long), "")
	if len(snippet) != freebuffErrorSnippetMax+len("...[truncated]") {
		t.Fatalf("snippet length = %d", len(snippet))
	}
	if got := freebuffBodySnippet([]byte("a\nb\tc  d"), ""); got != "a b c  d" {
		t.Fatalf("snippet = %q", got)
	}
	if got := freebuffBodySnippet(nil, ""); got != "empty body" {
		t.Fatalf("empty snippet = %q", got)
	}
}

func TestFreebuffCleanupContextIsBoundedAndDetached(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()

	cleanupCtx, cancelCleanup := freebuffCleanupContext(parent)
	defer cancelCleanup()
	if cleanupCtx.Err() != nil {
		t.Fatalf("cleanup context inherited cancellation: %v", cleanupCtx.Err())
	}
	deadline, ok := cleanupCtx.Deadline()
	if !ok {
		t.Fatal("cleanup context has no deadline")
	}
	remaining := time.Until(deadline)
	if remaining <= 0 || remaining > freebuffCleanupTimeout {
		t.Fatalf("cleanup deadline remaining = %v, want within %v", remaining, freebuffCleanupTimeout)
	}
}

func TestFreebuffSessionUnknownStatusDoesNotReflectValue(t *testing.T) {
	const secretStatus = "secret-status-from-upstream"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":%q}`, secretStatus)
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	_, _, err := executor.sessionRequest(context.Background(), auth, http.MethodGet, "model", "")
	if err == nil {
		t.Fatal("sessionRequest error = nil, want unknown-status failure")
	}
	if strings.Contains(err.Error(), secretStatus) {
		t.Fatalf("unknown session status leaked upstream value: %q", err.Error())
	}
}

func TestFreebuffSessionUsesCanonicalUserAgent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != freebuffJSONUserAgent {
			t.Fatalf("User-Agent = %q, want %q", got, freebuffJSONUserAgent)
		}
		_, _ = io.WriteString(w, `{"status":"none"}`)
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	if _, _, err := executor.sessionRequest(t.Context(), auth, http.MethodGet, "model", ""); err != nil {
		t.Fatalf("sessionRequest error = %v", err)
	}
}

func TestFreebuffCredentialStateSharedByAccountIdentity(t *testing.T) {
	executor := NewFreebuffExecutor(&config.Config{})
	attributes := map[string]string{
		cliproxyauth.AttributeAPIKey: testFreebuffToken, "base_url": "https://www.codebuff.com",
	}
	first := executor.stateFor(&cliproxyauth.Auth{ID: "first-config", Attributes: attributes})
	second := executor.stateFor(&cliproxyauth.Auth{ID: "second-config", Attributes: maps.Clone(attributes)})
	if first != second {
		t.Fatal("duplicate config entries for one account received distinct credential states")
	}
}

func TestFreebuffCredentialStateUsesEffectiveBaseURLIdentity(t *testing.T) {
	executor := NewFreebuffExecutor(&config.Config{})
	auth := func(baseURL string) *cliproxyauth.Auth {
		return freebuffTestAuth(baseURL, nil)
	}
	if executor.stateFor(auth("https://EXAMPLE.com/v1")) != executor.stateFor(auth("https://example.com")) {
		t.Fatal("equivalent effective base URLs received distinct credential states")
	}
	if executor.stateFor(auth("https://example.com/TenantA")) == executor.stateFor(auth("https://example.com/tenanta")) {
		t.Fatal("case-sensitive URL paths were merged into one credential state")
	}
}

func TestFreebuffCredentialStateEvictedOnExecutorReplacement(t *testing.T) {
	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth("https://www.codebuff.com", nil)
	before := executor.stateFor(auth)
	executor.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID)
	after := executor.stateFor(auth)
	if before == after {
		t.Fatal("idle credential state survived executor replacement cleanup")
	}
}

func TestFreebuffQueuedSessionCancellationReleasesInstance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var deletes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			cancel()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "queued", "model": "model-a", "instanceId": "queued-instance",
			})
		case http.MethodDelete:
			deletes++
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	if _, err := executor.waitForSession(ctx, auth, "model-a", "queued-instance"); err == nil {
		t.Fatal("waitForSession error = nil, want cancellation")
	}
	if deletes != 1 {
		t.Fatalf("DELETE calls = %d, want 1", deletes)
	}
}

func TestRunFreebuffSessionHeartbeatRefreshesSession(t *testing.T) {
	called := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called <- struct{}{}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "active", "model": "model-a", "instanceId": "instance-a",
		})
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	state.session = &freebuffSession{model: "model-a", instanceID: "instance-a"}
	ticks := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		executor.runSessionHeartbeat(ctx, auth, state, "model-a", "instance-a", ticks)
	}()
	ticks <- time.Now()
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("heartbeat request was not observed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not stop after cancellation")
	}
}

func TestFreebuffHeartbeatDoesNotRestoreReplacedSession(t *testing.T) {
	executor := NewFreebuffExecutor(&config.Config{})
	state := &freebuffCredentialState{
		lease:   make(chan struct{}, 1),
		session: &freebuffSession{model: "model-b", instanceID: "new-instance"},
	}
	executor.applyHeartbeatSession(
		state,
		"model-a",
		"old-instance",
		&freebuffSession{model: "model-a", instanceID: "old-instance"},
	)
	if state.session.instanceID != "new-instance" {
		t.Fatalf("heartbeat restored stale session: %#v", state.session)
	}
}

func TestFreebuffScannerFailureIsTypedBadGateway(t *testing.T) {
	err := consumeFreebuffSSE(errorReader{err: errors.New("read failed")}, func([]byte, map[string]any) error {
		return nil
	})
	var typed interface{ StatusCode() int }
	if !errors.As(err, &typed) || typed.StatusCode() != http.StatusBadGateway {
		t.Fatalf("error = %#v, want typed 502", err)
	}
}

func TestFreebuffScannerPreservesCancellation(t *testing.T) {
	err := consumeFreebuffSSE(errorReader{err: context.Canceled}, func([]byte, map[string]any) error {
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %#v, want context.Canceled", err)
	}
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestConsumeFreebuffSSERejectsTruncatedStream(t *testing.T) {
	err := consumeFreebuffSSE(strings.NewReader(`data: {"choices":[{"delta":{"content":"partial"}}]}`+"\n\n"), func(_ []byte, _ map[string]any) error {
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("consumeFreebuffSSE() error = %v, want truncation", err)
	}
}

func TestFreebuffExecutorStreamLifecycleAgainstMockUpstream(t *testing.T) {
	var runActions []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "deepseek/deepseek-v4-flash", "instanceId": "instance-1",
			})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		action, _ := body["action"].(string)
		runActions = append(runActions, action)
		if action == "START" {
			_ = json.NewEncoder(w).Encode(map[string]any{"runId": "run-1"})
		} else {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			`data: {"id":"chat-1","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}` + "\n\n" +
				`data: {"id":"chat-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
				"data: [DONE]\n\n",
		))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	req := cliproxyexecutor.Request{
		Model:   "deepseek/deepseek-v4-flash",
		Payload: []byte(`{"model":"deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FromString("openai"),
		OriginalRequest: req.Payload,
	}
	result, err := executor.ExecuteStream(t.Context(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var chunks int
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		chunks++
	}
	if chunks == 0 {
		t.Fatal("ExecuteStream() emitted no chunks")
	}
	if strings.Join(runActions, ",") != "START,FINISH" {
		t.Fatalf("run actions = %v, want START,FINISH", runActions)
	}
}

func TestFreebuffExecutorRetriesOneStaleSessionBeforeOutput(t *testing.T) {
	var sessionPosts, starts, finishes, chats int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sessionPosts++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "active", "model": "deepseek/deepseek-v4-flash",
			"instanceId": fmt.Sprintf("instance-%d", sessionPosts),
		})
	})
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["action"] == "START" {
			starts++
			_ = json.NewEncoder(w).Encode(map[string]any{"runId": fmt.Sprintf("run-%d", starts)})
			return
		}
		finishes++
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		chats++
		if chats == 1 {
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"error":"session_expired"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"chat-2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	result, err := executor.ExecuteStream(t.Context(), auth, cliproxyexecutor.Request{
		Model:   "deepseek/deepseek-v4-flash",
		Payload: []byte(`{"model":"deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
	if chats != 2 || starts != 2 || finishes != 2 || sessionPosts != 2 {
		t.Fatalf("chats=%d starts=%d finishes=%d sessionPosts=%d", chats, starts, finishes, sessionPosts)
	}
}

func TestFreebuffHTTPErrorTreatsNotFoundAsRequestScoped(t *testing.T) {
	t.Parallel()

	err := freebuffHTTPError(http.StatusNotFound, []byte(`{"error":"unknown tool"}`), nil)
	if err == nil {
		t.Fatal("freebuffHTTPError() = nil")
	}
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
		t.Fatalf("StatusCode() = %v, want 400", err)
	}
	scoped, ok := errors.AsType[cliproxyexecutor.RequestScopedError](err)
	if !ok || scoped == nil || !scoped.IsRequestScoped() {
		t.Fatalf("IsRequestScoped() = %v %v, want true", ok, err)
	}
	if !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("error should surface upstream detail for diagnosis: %q", err)
	}

	authErr := freebuffHTTPError(http.StatusUnauthorized, nil, nil, "sk-secret")
	if authScoped, authOK := errors.AsType[cliproxyexecutor.RequestScopedError](authErr); authOK && authScoped != nil && authScoped.IsRequestScoped() {
		t.Fatal("401 must keep credential cooldown")
	}
	if strings.Contains(authErr.Error(), "sk-secret") {
		t.Fatalf("error leaked the API key: %q", authErr)
	}
}

func TestFreebuffExecutorChatNotFoundIsRequestScoped(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "active", "model": "deepseek/deepseek-v4-flash", "instanceId": "instance-404",
		})
	})
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["action"] == "START" {
			_ = json.NewEncoder(w).Encode(map[string]any{"runId": "run-404"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"unknown tool get_weather"}}`, http.StatusNotFound)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	_, err := executor.ExecuteStream(t.Context(), auth, cliproxyexecutor.Request{
		Model:   "deepseek/deepseek-v4-flash",
		Payload: []byte(`{"model":"deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"weather?"}],"stream":true,"tools":[{"type":"function","function":{"name":"get_weather"}}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err == nil {
		t.Fatal("ExecuteStream() error = nil, want request-scoped 400")
	}
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
		t.Fatalf("ExecuteStream() status = %v, want 400", err)
	}
	scoped, ok := errors.AsType[cliproxyexecutor.RequestScopedError](err)
	if !ok || scoped == nil || !scoped.IsRequestScoped() {
		t.Fatalf("ExecuteStream() IsRequestScoped() = %v %v, want true", ok, err)
	}
}

func TestFreebuffFinishRunTreatsMissingRunAsSuccess(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"run not found"}`, http.StatusNotFound)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	err := executor.finishRun(t.Context(), auth, &freebuffRun{id: "run-gone", startedAt: time.Now()}, "completed", "chatcmpl-1", nil)
	if err != nil {
		t.Fatalf("finishRun() error = %v, want nil for missing run", err)
	}
}

func TestFreebuffFinishRunRetriesServerErrorOnce(t *testing.T) {
	t.Parallel()

	var finishes atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["action"] != "FINISH" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if finishes.Add(1) == 1 {
			http.Error(w, `{"error":"temporary"}`, http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	err := executor.finishRun(t.Context(), auth, &freebuffRun{id: "run-retry", startedAt: time.Now()}, "completed", "chatcmpl-2", nil)
	if err != nil {
		t.Fatalf("finishRun() error = %v, want nil after 502 retry", err)
	}
	if got := finishes.Load(); got != 2 {
		t.Fatalf("FINISH attempts = %d, want 2", got)
	}
}

func TestFreebuffResolveModelAcceptsProviderAliasAndShortNames(t *testing.T) {
	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth("", nil)
	cases := []struct {
		in, model, agent string
	}{
		{"freebuff", "z-ai/glm-5.3-flash", "base3-free-glm-5-3-flash"},
		{"codebuff", "z-ai/glm-5.3-flash", "base3-free-glm-5-3-flash"},
		{"glm-5.3-flash", "z-ai/glm-5.3-flash", "base3-free-glm-5-3-flash"},
		{"deepseek/deepseek-v4-flash", "deepseek/deepseek-v4-flash", "base3-free-deepseek-flash"},
		{"solar-pro4", "upstage/solar-pro4", "base3-free-solar-pro4"},
		{"mimo-v2.5", "mimo/mimo-v2.5", "base3-free-mimo"},
		{"openai/gpt-5.6-luna", "openai/gpt-5.6-luna", "base3-free-luna"},
	}
	for _, tc := range cases {
		model, agentID := executor.resolveModel(auth, tc.in)
		if model != tc.model || agentID != tc.agent {
			t.Fatalf("resolveModel(%q) = %q, %q, want %q, %q", tc.in, model, agentID, tc.model, tc.agent)
		}
	}
}

func TestFreebuffSessionAdmissionCoercesToAdmittedModel(t *testing.T) {
	var startBodies []string
	var chatPayloads []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"status":"none"}`)
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "deepseek/deepseek-v4-flash", "instanceId": "coerced-instance",
			})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		startBodies = append(startBodies, string(body))
		_ = json.NewEncoder(w).Encode(map[string]any{"runId": "run-coerced"})
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		chatPayloads = append(chatPayloads, string(body))
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	session, run, payload, resp, err := executor.openChat(t.Context(), auth, state, "model-a", "agent-a", []byte(`{"model":"model-a","messages":[]}`))
	if err != nil {
		t.Fatalf("openChat() error = %v", err)
	}
	defer resp.Body.Close()
	if session.model != "deepseek/deepseek-v4-flash" || session.instanceID != "coerced-instance" {
		t.Fatalf("session = %#v, want admitted deepseek model on coerced-instance", session)
	}
	if run == nil || run.id != "run-coerced" {
		t.Fatalf("run = %#v, want run-coerced", run)
	}
	if len(startBodies) != 1 || !strings.Contains(startBodies[0], `"agentId":"base3-free-deepseek-flash"`) {
		t.Fatalf("START bodies = %v, want catalog agent for the admitted model", startBodies)
	}
	if len(chatPayloads) != 1 || !strings.Contains(chatPayloads[0], `"model":"deepseek/deepseek-v4-flash"`) {
		t.Fatalf("chat payloads = %v, want coerced model", chatPayloads)
	}
	body := string(payload)
	if !strings.Contains(body, `"model":"deepseek/deepseek-v4-flash"`) {
		t.Fatalf("payload = %s, want coerced model", body)
	}
}

func TestFreebuffCoercedSessionReusedWithoutReadmission(t *testing.T) {
	var methods []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		switch r.Method {
		case http.MethodGet:
			if r.Header.Get("x-freebuff-instance-id") == "" {
				_, _ = io.WriteString(w, `{"status":"none"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "model-b", "instanceId": "coerced-instance",
			})
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "model-b", "instanceId": "coerced-instance",
			})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	if _, err := executor.ensureSession(t.Context(), auth, state, "model-a"); err != nil {
		t.Fatalf("ensureSession() first error = %v", err)
	}
	methods = nil
	session, err := executor.ensureSession(t.Context(), auth, state, "model-a")
	if err != nil {
		t.Fatalf("ensureSession() second error = %v", err)
	}
	if session.model != "model-b" || session.instanceID != "coerced-instance" {
		t.Fatalf("session = %#v, want coerced session reuse", session)
	}
	if got := strings.Join(methods, ","); got != "GET" {
		t.Fatalf("second admission methods = %s, want a single GET without re-admission", got)
	}
}

func TestFreebuffQueuedSessionActivationCoercesModel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "active", "model": "model-b", "instanceId": "activated-instance",
		})
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	session, err := executor.waitForSession(t.Context(), auth, "model-a", "queued-instance")
	if err != nil {
		t.Fatalf("waitForSession() error = %v", err)
	}
	if session.model != "model-b" || session.instanceID != "activated-instance" {
		t.Fatalf("session = %#v, want coerced activation", session)
	}
}

func TestFreebuffSessionAdmissionRetriesAfterModelLocked(t *testing.T) {
	var posts, deletes int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"status":"none"}`)
		case http.MethodPost:
			posts++
			if posts == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "model_locked", "model": "model-old", "instanceId": "locked-instance",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "model-a", "instanceId": "fresh-instance",
			})
		default:
			deletes++
			w.WriteHeader(http.StatusNoContent)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	session, err := executor.ensureSession(t.Context(), auth, state, "model-a")
	if err != nil {
		t.Fatalf("ensureSession() error = %v", err)
	}
	if session.instanceID != "fresh-instance" || posts != 2 || deletes != 1 {
		t.Fatalf("session = %#v, posts = %d, deletes = %d", session, posts, deletes)
	}
}

func TestFreebuffAPIKeyPrefersMetadataToken(t *testing.T) {
	metadataAuth := &cliproxyauth.Auth{
		ID:       "freebuff-file.json",
		Metadata: map[string]any{"access_token": testFreebuffMetadataToken},
	}
	if got := freebuffAPIKey(metadataAuth); got != testFreebuffMetadataToken {
		t.Fatalf("freebuffAPIKey(metadata) = %q, want %q", got, testFreebuffMetadataToken)
	}
	legacyAuth := &cliproxyauth.Auth{
		ID:         "freebuff-config",
		Attributes: map[string]string{cliproxyauth.AttributeAPIKey: testFreebuffToken},
	}
	if got := freebuffAPIKey(legacyAuth); got != testFreebuffToken {
		t.Fatalf("freebuffAPIKey(attributes) = %q, want %q", got, testFreebuffToken)
	}
	if got := freebuffAPIKey(nil); got != "" {
		t.Fatalf("freebuffAPIKey(nil) = %q, want empty", got)
	}
}

func TestFreebuffBaseURLPrefersMetadata(t *testing.T) {
	executor := NewFreebuffExecutor(&config.Config{})
	metadataAuth := &cliproxyauth.Auth{
		ID:       "freebuff-file.json",
		Metadata: map[string]any{"base_url": testFreebuffMirrorBase},
	}
	if got := executor.baseURL(metadataAuth); got != testFreebuffMirrorBase {
		t.Fatalf("baseURL(metadata) = %q, want fixture host", got)
	}
	attributeAuth := &cliproxyauth.Auth{
		ID:         "freebuff-config",
		Attributes: map[string]string{"base_url": testFreebuffMirrorBase},
	}
	if got := executor.baseURL(attributeAuth); got != testFreebuffMirrorBase {
		t.Fatalf("baseURL(attributes) = %q, want fixture host", got)
	}
	if got := executor.baseURL(nil); got != freebuffDefaultBaseURL {
		t.Fatalf("baseURL(nil) = %q, want default", got)
	}
}

func TestFreebuffSessionUsesMetadataCredential(t *testing.T) {
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"status":"none"}`)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "model-a", "instanceId": "instance-file",
			})
		}
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "freebuff-file.json",
		Metadata: map[string]any{"access_token": testFreebuffMetadataToken, "base_url": server.URL},
	}
	state := executor.stateFor(auth)
	session, err := executor.ensureSession(t.Context(), auth, state, "model-a")
	if err != nil {
		t.Fatalf("ensureSession() error = %v", err)
	}
	if session.instanceID != "instance-file" {
		t.Fatalf("session = %#v, want metadata-driven admission", session)
	}
	if authHeader != "Bearer "+testFreebuffMetadataToken {
		t.Fatalf("authorization header = %q, want metadata token", authHeader)
	}
}

func TestFreebuffSessionRequestsSendMultiSessionHeader(t *testing.T) {
	var methods []string
	var multiSessionHeaders []string
	var includeUnusedHeaders []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		multiSessionHeaders = append(multiSessionHeaders, r.Header.Get("x-freebuff-multi-session"))
		includeUnusedHeaders = append(includeUnusedHeaders, r.Header.Get("x-freebuff-include-unused-rate-limits"))
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"status":"none"}`)
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "active", "model": "model-a", "instanceId": "instance-new",
			})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	if _, err := executor.ensureSession(t.Context(), auth, state, "model-a"); err != nil {
		t.Fatalf("ensureSession() error = %v", err)
	}
	for i, method := range methods {
		if multiSessionHeaders[i] != "1" {
			t.Fatalf("%s request missing x-freebuff-multi-session=1 (got %q)", method, multiSessionHeaders[i])
		}
		if method == http.MethodGet && includeUnusedHeaders[i] != "1" {
			t.Fatalf("GET request missing x-freebuff-include-unused-rate-limits=1 (got %q)", includeUnusedHeaders[i])
		}
		if method != http.MethodGet && includeUnusedHeaders[i] != "" {
			t.Fatalf("%s request should not have x-freebuff-include-unused-rate-limits (got %q)", method, includeUnusedHeaders[i])
		}
	}
}

func TestFreebuffHeartbeatSendsHeartbeatHeader(t *testing.T) {
	called := make(chan struct{}, 1)
	var heartbeatHeaders []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heartbeatHeaders = append(heartbeatHeaders, r.Header.Get("x-freebuff-heartbeat"))
		called <- struct{}{}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "active", "model": "model-a", "instanceId": "instance-a",
		})
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	state := executor.stateFor(auth)
	state.session = &freebuffSession{model: "model-a", instanceID: "instance-a"}
	ticks := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		executor.runSessionHeartbeat(ctx, auth, state, "model-a", "instance-a", ticks)
	}()
	ticks <- time.Now()
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("heartbeat request was not observed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not stop after cancellation")
	}
	if len(heartbeatHeaders) == 0 {
		t.Fatal("no heartbeat requests observed")
	}
	if heartbeatHeaders[0] != "1" {
		t.Fatalf("heartbeat header = %q, want 1", heartbeatHeaders[0])
	}
}

func TestFreebuffExecutorAppliesThinkingReasoningEffort(t *testing.T) {
	var chatBodies []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "active", "model": "deepseek/deepseek-v4-flash", "instanceId": "instance-1",
		})
	})
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["action"] == "START" {
			_ = json.NewEncoder(w).Encode(map[string]any{"runId": "run-1"})
		} else {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		chatBodies = append(chatBodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			`data: {"id":"chat-1","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
				"data: [DONE]\n\n",
		))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	req := cliproxyexecutor.Request{
		Model:   "deepseek/deepseek-v4-flash(high)",
		Payload: []byte(`{"model":"deepseek/deepseek-v4-flash(high)","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FromString("openai"),
		OriginalRequest: req.Payload,
	}
	result, err := executor.ExecuteStream(t.Context(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
	if len(chatBodies) == 0 {
		t.Fatal("no chat requests observed")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(chatBodies[0]), &payload); err != nil {
		t.Fatalf("unmarshal chat body: %v", err)
	}
	effort, _ := payload["reasoning_effort"].(string)
	if effort != "high" {
		t.Fatalf("reasoning_effort = %q, want high (suffix should be applied)", effort)
	}
}

func TestFreebuffValidateImpressionURL(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{name: "valid https", url: "https://ads.example.com/impression?id=123", wantErr: false},
		{name: "valid http", url: "http://ads.example.com/impression", wantErr: false},
		{name: "reject ftp", url: "ftp://ads.example.com/file", wantErr: true},
		{name: "reject javascript", url: "javascript:alert(1)", wantErr: true},
		{name: "reject localhost", url: "http://localhost/impression", wantErr: true},
		{name: "reject localhost subdomain", url: "http://ads.localhost/impression", wantErr: true},
		{name: "reject .local", url: "http://host.local/impression", wantErr: true},
		{name: "reject .internal", url: "http://host.internal/impression", wantErr: true},
		{name: "reject empty host", url: "http:///impression", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := freebuffValidateImpressionURL(tt.url)
			if (err != nil) != tt.wantErr {
				t.Fatalf("freebuffValidateImpressionURL(%q) error = %v, wantErr %v", tt.url, err, tt.wantErr)
			}
		})
	}
}

func TestFreebuffRefreshAdsSuccess(t *testing.T) {
	var adRequests, impressionRequests int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ads", func(w http.ResponseWriter, r *http.Request) {
		adRequests++
		if r.Method != http.MethodPost {
			t.Fatalf("ad request method = %s, want POST", r.Method)
		}
		if r.Header.Get("Authorization") == "" {
			t.Fatal("ad request missing Authorization header")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ads": []map[string]any{
				{
					"title":         "Test Ad",
					"impressionUrl": "https://ads.example.com/impression?id=test",
				},
			},
		})
	})
	mux.HandleFunc("/api/v1/ads/impression", func(w http.ResponseWriter, r *http.Request) {
		impressionRequests++
		if r.Method != http.MethodPost {
			t.Fatalf("impression request method = %s, want POST", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	if !executor.freebuffRefreshAds(t.Context(), auth) {
		t.Fatal("freebuffRefreshAds() = false, want true")
	}
	if adRequests != 1 {
		t.Fatalf("ad requests = %d, want 1", adRequests)
	}
	if impressionRequests != 1 {
		t.Fatalf("impression requests = %d, want 1", impressionRequests)
	}
}

func TestFreebuffRefreshAdsNoAds(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ads", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ads": []any{}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	if executor.freebuffRefreshAds(t.Context(), auth) {
		t.Fatal("freebuffRefreshAds() = true, want false (no ads)")
	}
}

func TestFreebuffRefreshAdsInvalidImpressionURL(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ads", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ads": []map[string]any{
				{
					"title":         "Malicious Ad",
					"impressionUrl": "http://localhost/impression",
				},
			},
		})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	if executor.freebuffRefreshAds(t.Context(), auth) {
		t.Fatal("freebuffRefreshAds() = true, want false (invalid impression URL)")
	}
}

func TestFreebuffQueuedPollDelayAndMessage(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want time.Duration
	}{
		{0, freebuffQueuedPollDefault},
		{200 * time.Millisecond, freebuffQueuedPollMin},
		{3 * time.Second, 3 * time.Second},
		{30 * time.Second, freebuffQueuedPollMax},
	}
	for _, tc := range cases {
		if got := freebuffQueuedPollDelay(tc.in); got != tc.want {
			t.Fatalf("freebuffQueuedPollDelay(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
	session := &freebuffSession{position: 2, queueDepth: 5, estimatedWait: 4 * time.Second}
	if got := freebuffQueueMessage("session queued", session); !strings.Contains(got, "position 2/5") || !strings.Contains(got, "retry in about 4s") {
		t.Fatalf("freebuffQueueMessage() = %q", got)
	}
	if got := freebuffQueueMessage("session queued", nil); got != "freebuff: session queued" {
		t.Fatalf("freebuffQueueMessage(nil) = %q", got)
	}
}

func TestFreebuffMissingRunErrorDetection(t *testing.T) {
	if !isFreebuffMissingRunError(http.StatusBadRequest, []byte(`{"error":"runid not found"}`)) {
		t.Fatal("runid not found should be treated as a missing run")
	}
	if !isFreebuffMissingRunError(http.StatusBadRequest, []byte(`{"message":"RunId not running"}`)) {
		t.Fatal("runid not running should be treated as a missing run")
	}
	if isFreebuffMissingRunError(http.StatusBadRequest, []byte(`{"error":"invalid_request_error"}`)) {
		t.Fatal("unrelated 400 must not be treated as a missing run")
	}
	if isFreebuffMissingRunError(http.StatusInternalServerError, []byte(`{"error":"run not found"}`)) {
		t.Fatal("500 must not be treated as a missing run")
	}
}

func TestFreebuffHTTPErrorMarksAccountSuspendedTOS(t *testing.T) {
	err := freebuffHTTPError(http.StatusForbidden, []byte(`{"error":"account_suspended","message":"suspended"}`), nil, "sk-secret")
	var tos interface{ IsTOSViolation() bool }
	if !errors.As(err, &tos) || tos == nil || !tos.IsTOSViolation() {
		t.Fatalf("account_suspended error must be marked as TOS violation: %#v", err)
	}
	if strings.Contains(err.Error(), "sk-secret") {
		t.Fatalf("error leaked secret: %q", err.Error())
	}
	plain := freebuffHTTPError(http.StatusForbidden, []byte(`{"error":"country_blocked"}`), nil)
	var plainTOS interface{ IsTOSViolation() bool }
	if errors.As(plain, &plainTOS) && plainTOS != nil && plainTOS.IsTOSViolation() {
		t.Fatalf("country_blocked must not be marked as TOS violation: %#v", plain)
	}
}

func TestFreebuffChatSendsProtocolHeaders(t *testing.T) {
	var headers http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = r.Header.Clone()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	resp, err := executor.chat(t.Context(), auth, []byte(`{}`), "z-ai/glm-5.3-flash", "instance-9")
	if err != nil {
		t.Fatalf("chat() error = %v", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Errorf("close body: %v", errClose)
		}
	}()
	for key, want := range map[string]string{
		"x-freebuff-sse-gzip-recovery": "1",
		"x-freebuff-model":             "z-ai/glm-5.3-flash",
		"x-freebuff-instance-id":       "instance-9",
		"x-freebuff-multi-session":     "1",
	} {
		if got := headers.Get(key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestFreebuffExecutorRetriesOnceAfterMissingRun(t *testing.T) {
	var chats, starts int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "active", "model": "deepseek/deepseek-v4-flash", "instanceId": "instance-1",
		})
	})
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["action"] == "START" {
			n := atomic.AddInt32(&starts, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{"runId": "run-1" + string(rune('0'+n))})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&chats, 1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"runid not found"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			`data: {"id":"chat-1","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
				"data: [DONE]\n\n",
		))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, nil)
	req := cliproxyexecutor.Request{
		Model:   "deepseek/deepseek-v4-flash",
		Payload: []byte(`{"model":"deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")}
	result, err := executor.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
	if got := atomic.LoadInt32(&chats); got != 2 {
		t.Fatalf("chat calls = %d, want 2 (one retry after missing run)", got)
	}
	if got := atomic.LoadInt32(&starts); got != 2 {
		t.Fatalf("START calls = %d, want 2", got)
	}
}

func TestFreebuffExecuteStreamReleasesLeaseOnPrepError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "active", "model": "deepseek/deepseek-v4-flash", "instanceId": "instance-lease",
		})
	})
	mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["action"] == "START" {
			_ = json.NewEncoder(w).Encode(map[string]any{"runId": "run-lease"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			`data: {"id":"chat-lease","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
				"data: [DONE]\n\n",
		))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, map[string]string{cliproxyauth.AttributeAPIKey: "key-lease-release-test"})
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")}

	// 1. Trigger prep failure with malformed JSON.
	badReq := cliproxyexecutor.Request{
		Model:   "deepseek/deepseek-v4-flash",
		Payload: []byte(`{not-valid-json`),
	}
	if _, err := executor.ExecuteStream(context.Background(), auth, badReq, opts); err == nil {
		t.Fatal("expected error for malformed JSON payload")
	}

	// 2. Trigger prep failure with JSON non-object (reaches buildFreebuffPayload after acquiring lease).
	arrayReq := cliproxyexecutor.Request{
		Model:   "deepseek/deepseek-v4-flash",
		Payload: []byte(`[]`),
	}
	if _, err := executor.ExecuteStream(context.Background(), auth, arrayReq, opts); err == nil {
		t.Fatal("expected error for non-object JSON payload")
	}

	// 3. Subsequent valid request must acquire the credential lease without deadlocking.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	goodReq := cliproxyexecutor.Request{
		Model:   "deepseek/deepseek-v4-flash",
		Payload: []byte(`{"model":"deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
	}
	result, err := executor.ExecuteStream(ctx, auth, goodReq, opts)
	if err != nil {
		t.Fatalf("valid ExecuteStream after prep error failed (lease leaked?): %v", err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
}

func TestFreebuffCoercedModelReclampsReasoningEffort(t *testing.T) {
	cases := []struct {
		name            string
		requestedModel  string
		admittedModel   string
		requestedEffort string
		wantEffort      string
		wantPresent     bool
	}{
		{
			name:            "coerced to non-reasoning model strips effort",
			requestedModel:  "openai/gpt-5.6-luna",
			admittedModel:   "upstage/solar-pro4",
			requestedEffort: "xhigh",
			wantPresent:     false,
		},
		{
			name:            "coerced to 3-step ladder clamps medium to high",
			requestedModel:  "openai/gpt-5.6-luna",
			admittedModel:   "deepseek/deepseek-v4-flash",
			requestedEffort: "medium",
			wantEffort:      "high",
			wantPresent:     true,
		},
		{
			name:            "coerced to 3-step ladder clamps xhigh to max",
			requestedModel:  "openai/gpt-5.6-luna",
			admittedModel:   "deepseek/deepseek-v4-flash",
			requestedEffort: "xhigh",
			wantEffort:      "max",
			wantPresent:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capturedBody map[string]any
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/freebuff/session", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "active", "model": tc.admittedModel, "instanceId": "inst-coerce",
				})
			})
			mux.HandleFunc("/api/v1/agent-runs", func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["action"] == "START" {
					_ = json.NewEncoder(w).Encode(map[string]any{"runId": "run-coerce"})
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&capturedBody)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					`data: {"id":"chat-coerce","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
						"data: [DONE]\n\n",
				))
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			executor := NewFreebuffExecutor(&config.Config{})
			auth := freebuffTestAuth(server.URL, map[string]string{cliproxyauth.AttributeAPIKey: "key-coerce-" + tc.name})
			req := cliproxyexecutor.Request{
				Model: tc.requestedModel,
				Payload: []byte(fmt.Sprintf(
					`{"model":%q,"messages":[{"role":"user","content":"hi"}],"reasoning_effort":%q,"stream":true}`,
					tc.requestedModel, tc.requestedEffort,
				)),
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")}
			result, err := executor.ExecuteStream(context.Background(), auth, req, opts)
			if err != nil {
				t.Fatalf("ExecuteStream() error = %v", err)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
			}
			if capturedBody["model"] != tc.admittedModel {
				t.Fatalf("upstream model = %v, want %q", capturedBody["model"], tc.admittedModel)
			}
			gotEffort, exists := capturedBody["reasoning_effort"]
			if exists != tc.wantPresent {
				t.Fatalf("reasoning_effort present = %v (%v), want %v", exists, gotEffort, tc.wantPresent)
			}
			if tc.wantPresent && gotEffort != tc.wantEffort {
				t.Fatalf("reasoning_effort = %v, want %q", gotEffort, tc.wantEffort)
			}
		})
	}
}

func TestFreebuffCorruptGzipResponseReturns502(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("definitely-not-gzip"))
	}))
	defer server.Close()

	executor := NewFreebuffExecutor(&config.Config{})
	auth := freebuffTestAuth(server.URL, map[string]string{cliproxyauth.AttributeAPIKey: "key-corrupt-gzip"})

	_, err := executor.chat(t.Context(), auth, []byte(`{}`), "z-ai/glm-5.3-flash", "inst-1")
	if err == nil {
		t.Fatal("chat() expected error on corrupt gzip response")
	}
	var sc interface{ StatusCode() int }
	if !errors.As(err, &sc) || sc.StatusCode() != http.StatusBadGateway {
		t.Fatalf("chat() error = %v, want 502 BadGateway statusErr", err)
	}

	_, _, sessErr := executor.sessionRequest(t.Context(), auth, http.MethodGet, "z-ai/glm-5.3-flash", "")
	if sessErr == nil {
		t.Fatal("sessionRequest() expected error on corrupt gzip response")
	}
	if !errors.As(sessErr, &sc) || sc.StatusCode() != http.StatusBadGateway {
		t.Fatalf("sessionRequest() error = %v, want 502 BadGateway statusErr", sessErr)
	}
}
