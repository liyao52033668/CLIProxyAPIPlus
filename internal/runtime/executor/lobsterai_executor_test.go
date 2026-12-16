package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	_ "github.com/router-for-me/CLIProxyAPI/v7/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

const testLobsterAIBase = "https://lobsterai-fixture.example"

// fixtureToken builds a non-secret placeholder at runtime so no credential-like
// literal is committed to the repository.
func fixtureToken(name string) string {
	return strings.Join([]string{"fixture", name}, "-")
}

// lobsterAITestAuth builds an auth record bound to a fixture upstream.
func lobsterAITestAuth(baseURL string) *cliproxyauth.Auth {
	auth := &cliproxyauth.Auth{
		ID:       "lobsterai-test",
		Provider: "lobsterai",
		Metadata: map[string]any{
			"access_token":  fixtureToken("access"),
			"refresh_token": fixtureToken("refresh"),
			"user_id":       "yid-fixture",
		},
		Attributes: map[string]string{"auth_kind": "oauth"},
	}
	if baseURL != "" {
		auth.Metadata["base_url"] = baseURL
		auth.Attributes["base_url"] = baseURL
	}
	return auth
}

// allowLoopbackBaseURLForTest relaxes the SSRF guard so httptest servers (which
// bind to loopback) can act as the upstream within a test.
func allowLoopbackBaseURLForTest(t *testing.T) {
	t.Helper()
	original := lobsterAIValidateBaseURL
	lobsterAIValidateBaseURL = func(raw string) (string, error) {
		return strings.TrimRight(strings.TrimSpace(raw), "/"), nil
	}
	t.Cleanup(func() { lobsterAIValidateBaseURL = original })
}

func TestResolveBaseURLRejectsUnsafeOverride(t *testing.T) {
	// Production validation must reject a loopback override.
	if _, errResolve := resolveBaseURL("http://127.0.0.1:9000"); errResolve == nil {
		t.Fatal("resolveBaseURL accepted a loopback override")
	}
	if got, errResolve := resolveBaseURL(""); errResolve != nil || got != "https://lobsterai-server.youdao.com" {
		t.Fatalf("resolveBaseURL(\"\") = %q, %v; want the default upstream", got, errResolve)
	}
}

func TestLobsterAIPrepareRequestSetsIdentityHeaders(t *testing.T) {
	executor := NewLobsterAIExecutor(&config.Config{})
	req, errNew := http.NewRequest(http.MethodPost, "https://example.com/api/proxy/v1/chat/completions", nil)
	if errNew != nil {
		t.Fatalf("build request: %v", errNew)
	}
	if errPrepare := executor.PrepareRequest(req, lobsterAITestAuth("")); errPrepare != nil {
		t.Fatalf("PrepareRequest: %v", errPrepare)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+fixtureToken("access") {
		t.Fatalf("Authorization = %q, want bearer access token", got)
	}
	if got := req.Header.Get("X-LobsterAI-Client-Capabilities"); !strings.Contains(got, "kimi-k3-agentic-v1") {
		t.Fatalf("capabilities header = %q, want the agentic capability", got)
	}
	if got := req.Header.Get("X-LobsterAI-Client-Version"); got == "" {
		t.Fatal("client version header is empty")
	}
}

func TestLobsterAIPrepareRequestRejectsMissingToken(t *testing.T) {
	executor := NewLobsterAIExecutor(&config.Config{})
	req, _ := http.NewRequest(http.MethodPost, "https://example.com", nil)
	if errPrepare := executor.PrepareRequest(req, &cliproxyauth.Auth{}); errPrepare == nil {
		t.Fatal("PrepareRequest accepted an auth without an access token")
	}
}

// assertLobsterAIUpstreamAuth pins the headers every upstream chat request must
// carry. helps.DoStream forwards the supplied headers verbatim and injects no
// credentials, so a missing bearer token reaches the upstream as an anonymous
// request that it answers with its "session expired" error.
func assertLobsterAIUpstreamAuth(t *testing.T, r *http.Request) {
	t.Helper()
	if got := r.Header.Get("Authorization"); got != "Bearer "+fixtureToken("access") {
		t.Fatalf("upstream Authorization = %q, want the credential bearer token", got)
	}
	if got := r.Header.Get("X-LobsterAI-Client-Capabilities"); !strings.Contains(got, "kimi-k3-agentic-v1") {
		t.Fatalf("upstream capabilities header = %q, want the agentic capability", got)
	}
	if got := r.Header.Get("X-LobsterAI-Client-Version"); got == "" {
		t.Fatal("upstream client version header is empty")
	}
	if got := r.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("upstream Content-Type = %q, want application/json", got)
	}
}

func TestForceLobsterAIStreamAlwaysEnablesStreaming(t *testing.T) {
	updated := forceLobsterAIStream([]byte(`{"model":"glm-5","stream":false}`))
	if !strings.Contains(string(updated), `"stream":true`) {
		t.Fatalf("body = %s, want stream forced to true", updated)
	}
}

func TestApplyLobsterAIUpstreamModelStripsNamespaceAndSuffix(t *testing.T) {
	cases := map[string]string{
		"lobsterai/glm-5":      "glm-5",
		"glm-5(high)":          "glm-5",
		"lobsterai/glm-5(max)": "glm-5",
		"deepseek-v4-pro":      "deepseek-v4-pro",
	}
	for input, want := range cases {
		updated := applyLobsterAIUpstreamModel([]byte(`{"model":"placeholder"}`), input)
		var decoded struct {
			Model string `json:"model"`
		}
		if errUnmarshal := json.Unmarshal(updated, &decoded); errUnmarshal != nil {
			t.Fatalf("unmarshal %q: %v", input, errUnmarshal)
		}
		if decoded.Model != want {
			t.Fatalf("model for %q = %q, want %q", input, decoded.Model, want)
		}
	}
}

const lobsterAIStreamFixture = `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1753600000,"model":"glm-5","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1753600000,"model":"glm-5","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1753600000,"model":"glm-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1753600000,"model":"glm-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"weather\"}"}}]},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1753600000,"model":"glm-5","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}

data: [DONE]
`

func TestAggregateLobsterAIStreamMergesDeltasAndToolCalls(t *testing.T) {
	aggregated, usageDetail, errAggregate := aggregateLobsterAIStream(strings.NewReader(lobsterAIStreamFixture), "glm-5")
	if errAggregate != nil {
		t.Fatalf("aggregateLobsterAIStream: %v", errAggregate)
	}
	var decoded struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if errUnmarshal := json.Unmarshal(aggregated, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal aggregated response: %v", errUnmarshal)
	}
	if decoded.Object != "chat.completion" {
		t.Fatalf("object = %q, want chat.completion", decoded.Object)
	}
	if decoded.ID != "chatcmpl-1" || decoded.Model != "glm-5" {
		t.Fatalf("id/model = %q/%q, want chatcmpl-1/glm-5", decoded.ID, decoded.Model)
	}
	if len(decoded.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(decoded.Choices))
	}
	choice := decoded.Choices[0]
	if choice.Message.Content != "Hello" {
		t.Fatalf("content = %q, want Hello", choice.Message.Content)
	}
	if choice.Message.Role != "assistant" {
		t.Fatalf("role = %q, want assistant", choice.Message.Role)
	}
	if choice.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason = %q, want tool_calls", choice.FinishReason)
	}
	if len(choice.Message.ToolCalls) != 1 {
		t.Fatalf("tool_calls = %d, want 1", len(choice.Message.ToolCalls))
	}
	call := choice.Message.ToolCalls[0]
	if call.ID != "call-1" || call.Type != "function" || call.Function.Name != "lookup" {
		t.Fatalf("unexpected tool call %#v", call)
	}
	if call.Function.Arguments != `{"q":"weather"}` {
		t.Fatalf("arguments = %q, want the concatenated fragments", call.Function.Arguments)
	}
	if decoded.Usage.TotalTokens != 18 || usageDetail.TotalTokens != 18 {
		t.Fatalf("usage = %+v (detail %+v), want 18 total tokens", decoded.Usage, usageDetail)
	}
}

func TestAggregateLobsterAIStreamKeepsReasoningContent(t *testing.T) {
	stream := `data: {"id":"c2","model":"glm-5","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"thinking"},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"c2","model":"glm-5","choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	aggregated, _, errAggregate := aggregateLobsterAIStream(strings.NewReader(stream), "glm-5")
	if errAggregate != nil {
		t.Fatalf("aggregateLobsterAIStream: %v", errAggregate)
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				ReasoningContent string `json:"reasoning_content"`
				Content          string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if errUnmarshal := json.Unmarshal(aggregated, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal aggregated response: %v", errUnmarshal)
	}
	if len(decoded.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(decoded.Choices))
	}
	if decoded.Choices[0].Message.ReasoningContent != "thinking" {
		t.Fatalf("reasoning_content = %q, want thinking", decoded.Choices[0].Message.ReasoningContent)
	}
	if decoded.Choices[0].Message.Content != "answer" {
		t.Fatalf("content = %q, want answer", decoded.Choices[0].Message.Content)
	}
}

func TestAggregateLobsterAIStreamRejectsEmptyBody(t *testing.T) {
	if _, _, errAggregate := aggregateLobsterAIStream(strings.NewReader(""), "glm-5"); errAggregate == nil {
		t.Fatal("aggregateLobsterAIStream accepted an empty stream")
	}
}

func TestLobsterAIStreamErrorSurfacesBusinessFailures(t *testing.T) {
	frame := []byte(`data: {"code":40100,"message":"登录已过期"}`)
	errFrame := lobsterAIStreamError(frame, "glm-5")
	if errFrame == nil {
		t.Fatal("lobsterAIStreamError returned nil for an expired session frame")
	}
	statusValue, ok := errFrame.(interface{ StatusCode() int })
	if !ok {
		t.Fatalf("error type %T does not expose StatusCode()", errFrame)
	}
	if statusValue.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", statusValue.StatusCode())
	}

	quotaFrame := []byte(`data: {"code":40202,"message":"积分额度已用完"}`)
	quotaErr := lobsterAIStreamError(quotaFrame, "glm-5")
	quotaStatus, ok := quotaErr.(interface{ StatusCode() int })
	if !ok {
		t.Fatalf("error type %T does not expose StatusCode()", quotaErr)
	}
	if quotaStatus.StatusCode() != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", quotaStatus.StatusCode())
	}

	// Regular content frames and the terminator must not be treated as errors.
	if errFrame := lobsterAIStreamError([]byte(`data: {"id":"x","choices":[]}`), "glm-5"); errFrame != nil {
		t.Fatalf("lobsterAIStreamError flagged a content frame: %v", errFrame)
	}
	if errFrame := lobsterAIStreamError([]byte("data: [DONE]"), "glm-5"); errFrame != nil {
		t.Fatalf("lobsterAIStreamError flagged the stream terminator: %v", errFrame)
	}
	// A frame carrying choices is a content frame even if it mentions an error field.
	if errFrame := lobsterAIStreamError([]byte(`data: {"choices":[{"delta":{}}],"error":{"message":"x"}}`), "glm-5"); errFrame != nil {
		t.Fatalf("lobsterAIStreamError flagged a content frame with an error field: %v", errFrame)
	}
	// The user endpoints answer HTTP 200 with code -1 for a rejected credential.
	notLoggedIn := lobsterAIStreamError([]byte(`{"code":-1,"message":"未登录","data":null}`), "glm-5")
	if notLoggedIn == nil {
		t.Fatal("lobsterAIStreamError returned nil for a not-logged-in envelope")
	}
	notLoggedInStatus, ok := notLoggedIn.(interface{ StatusCode() int })
	if !ok {
		t.Fatalf("error type %T does not expose StatusCode()", notLoggedIn)
	}
	if notLoggedInStatus.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", notLoggedInStatus.StatusCode())
	}
}

// TestAggregateLobsterAIStreamSurfacesErrorEnvelope covers an upstream that
// answers HTTP 200 with a JSON error envelope instead of an SSE stream.
func TestAggregateLobsterAIStreamSurfacesErrorEnvelope(t *testing.T) {
	body := `{"code":40100,"message":"登录已过期，请重新登录","data":null}`
	_, _, errAggregate := aggregateLobsterAIStream(strings.NewReader(body), "glm-5")
	if errAggregate == nil {
		t.Fatal("aggregateLobsterAIStream returned nil error for an error envelope")
	}
	statusValue, ok := errAggregate.(interface{ StatusCode() int })
	if !ok {
		t.Fatalf("error type %T does not expose StatusCode()", errAggregate)
	}
	if statusValue.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", statusValue.StatusCode())
	}
}

func TestLobsterAIExecutorExecuteStreamForcesStreamingUpstream(t *testing.T) {
	allowLoopbackBaseURLForTest(t)

	var gotPath string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertLobsterAIUpstreamAuth(t, r)
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c3\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	executor := NewLobsterAIExecutor(&config.Config{})
	auth := lobsterAITestAuth(server.URL)
	req := cliproxyexecutor.Request{
		Model:   "glm-5",
		Payload: []byte(`{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"stream":false}`),
	}
	opts := cliproxyexecutor.Options{
		Stream:       true,
		SourceFormat: sdktranslator.FormatOpenAI,
	}
	result, errStream := executor.ExecuteStream(context.Background(), auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream: %v", errStream)
	}
	if result == nil || result.Chunks == nil {
		t.Fatal("ExecuteStream returned no chunk stream")
	}
	var chunks []string
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		chunks = append(chunks, string(chunk.Payload))
	}
	if gotPath != "/api/proxy/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want the official proxy path", gotPath)
	}
	if gotBody["stream"] != true {
		t.Fatalf("upstream stream flag = %#v, want true", gotBody["stream"])
	}
	if gotBody["model"] != "glm-5" {
		t.Fatalf("upstream model = %#v, want glm-5", gotBody["model"])
	}
	if len(chunks) == 0 {
		t.Fatal("ExecuteStream produced no chunks")
	}
}

func TestLobsterAIExecutorExecuteAggregatesNonStreaming(t *testing.T) {
	allowLoopbackBaseURLForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertLobsterAIUpstreamAuth(t, r)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c4\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c4\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	executor := NewLobsterAIExecutor(&config.Config{})
	auth := lobsterAITestAuth(server.URL)
	req := cliproxyexecutor.Request{
		Model:   "glm-5",
		Payload: []byte(`{"model":"glm-5","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	response, errExecute := executor.Execute(context.Background(), auth, req, opts)
	if errExecute != nil {
		t.Fatalf("Execute: %v", errExecute)
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if errUnmarshal := json.Unmarshal(response.Payload, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal response: %v", errUnmarshal)
	}
	if len(decoded.Choices) != 1 || decoded.Choices[0].Message.Content != "ok" {
		t.Fatalf("unexpected aggregated response %s", response.Payload)
	}
}

func TestLobsterAIExecutorRefreshRotatesTokenAndSignals(t *testing.T) {
	allowLoopbackBaseURLForTest(t)

	rotatedAccess := fixtureToken("rotated-access")
	rotatedRefresh := fixtureToken("rotated-refresh")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/refresh":
			payload := fmt.Sprintf(
				`{"code":0,"data":{"accessToken":%q,"refreshToken":%q,"expiresIn":3600}}`,
				rotatedAccess, rotatedRefresh,
			)
			_, _ = w.Write([]byte(payload))
		case "/api/user/profile-summary":
			_, _ = w.Write([]byte(`{"code":0,"data":{"totalCreditsRemaining":42}}`))
		case "/api/user/quota":
			_, _ = w.Write([]byte(`{"code":0,"data":{"monthlyCreditsLimit":100,"monthlyCreditsUsed":58,"planName":"Standard","subscriptionStatus":"active"}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	executor := NewLobsterAIExecutor(&config.Config{})
	auth := lobsterAITestAuth(server.URL)
	updated, errRefresh := executor.Refresh(context.Background(), auth)
	if errRefresh != nil {
		t.Fatalf("Refresh: %v", errRefresh)
	}
	if updated == auth {
		t.Fatal("Refresh returned the original auth pointer, want a clone")
	}
	if got, _ := updated.Metadata["access_token"].(string); got != rotatedAccess {
		t.Fatalf("access_token = %q, want the rotated token", got)
	}
	if got, _ := updated.Metadata["refresh_token"].(string); got != rotatedRefresh {
		t.Fatalf("refresh_token = %q, want the rotated token", got)
	}
	if _, ok := updated.Metadata["expires_at"].(string); !ok {
		t.Fatalf("expires_at = %#v, want an RFC3339 string", updated.Metadata["expires_at"])
	}
	if got := updated.Quota.Signals["total_credits_remaining"]; got != "42" {
		t.Fatalf("total_credits_remaining = %q, want 42", got)
	}
	if got := updated.Quota.Signals["plan"]; got != "Standard" {
		t.Fatalf("plan = %q, want Standard", got)
	}
	// The original record must stay untouched so a failed save cannot corrupt state.
	if auth.Metadata["access_token"] != fixtureToken("access") {
		t.Fatal("Refresh mutated the original auth metadata")
	}
}

func TestLobsterAIExecutorRefreshSurfacesSessionExpiry(t *testing.T) {
	allowLoopbackBaseURLForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":40100,"message":"登录已过期，请重新登录"}`))
	}))
	defer server.Close()

	executor := NewLobsterAIExecutor(&config.Config{})
	auth := lobsterAITestAuth(server.URL)
	updated, errRefresh := executor.Refresh(context.Background(), auth)
	if errRefresh == nil {
		t.Fatal("Refresh returned nil error for a rejected refresh token")
	}
	if updated != auth {
		t.Fatal("Refresh must return the original auth on failure")
	}
}

func TestLobsterAIExecutorAppliesThinkingEffort(t *testing.T) {
	allowLoopbackBaseURLForTest(t)

	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertLobsterAIUpstreamAuth(t, r)
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c5\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	executor := NewLobsterAIExecutor(&config.Config{})
	auth := lobsterAITestAuth(server.URL)
	// The thinking suffix must reach the upstream body as a discrete level.
	req := cliproxyexecutor.Request{
		Model:   "glm-5(high)",
		Payload: []byte(`{"model":"glm-5(high)","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	if _, errExecute := executor.Execute(context.Background(), auth, req, opts); errExecute != nil {
		t.Fatalf("Execute: %v", errExecute)
	}
	if gotBody["reasoning_effort"] != "high" {
		t.Fatalf("reasoning_effort = %#v, want high", gotBody["reasoning_effort"])
	}
	// The suffix must be stripped from the wire model id.
	if gotBody["model"] != "glm-5" {
		t.Fatalf("model = %#v, want glm-5 without the suffix", gotBody["model"])
	}
}

func TestFetchLobsterAIModelsUsesUpstreamCatalog(t *testing.T) {
	allowLoopbackBaseURLForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The catalog GET carries the credential headers but no Content-Type
		// (that is chat-request specific), so assert them directly.
		if got := r.Header.Get("Authorization"); got != "Bearer "+fixtureToken("access") {
			t.Fatalf("upstream Authorization = %q, want the credential bearer token", got)
		}
		if got := r.Header.Get("X-LobsterAI-Client-Version"); got == "" {
			t.Fatal("upstream request is missing the client version header")
		}
		if r.URL.Path != "/api/models/available" {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":[` +
			`{"modelId":"MiniMax-M3","modelName":"MiniMax M3"},` +
			`{"modelId":"minimax-m3","modelName":"Lowercase Fixture"},` +
			`{"modelId":"brand-new-model","modelName":"Brand New"}]}`))
	}))
	defer server.Close()

	models := FetchLobsterAIModels(context.Background(), lobsterAITestAuth(server.URL), &config.Config{})
	if len(models) != 3 {
		t.Fatalf("model count = %d, want 3", len(models))
	}

	// Unknown upstream ids get minimal usable defaults.
	var fresh *registry.ModelInfo
	var lowered *registry.ModelInfo
	for _, model := range models {
		switch model.ID {
		case "brand-new-model":
			fresh = model
		case "minimax-m3":
			lowered = model
		}
	}
	if fresh == nil {
		t.Fatal("brand-new-model missing from the merged catalog")
	}
	if fresh.Type != "lobsterai" || fresh.DisplayName != "Brand New" {
		t.Fatalf("fresh entry = %#v, want the lobsterai type and upstream name", fresh)
	}
	if len(fresh.SupportedEndpoints) != 1 || fresh.SupportedEndpoints[0] != "/chat/completions" {
		t.Fatalf("fresh endpoints = %#v, want the chat completions endpoint", fresh.SupportedEndpoints)
	}
	// Case-insensitive enrichment: a casing variant still reuses the static
	// metadata while keeping the upstream identifier.
	if lowered == nil || lowered.DisplayName != "MiniMax M3" {
		t.Fatalf("lowercase entry = %#v, want the static metadata under the upstream casing", lowered)
	}

	// Known ids keep the static catalog metadata.
	var enriched *registry.ModelInfo
	for _, model := range models {
		if model.ID == "MiniMax-M3" {
			enriched = model
		}
	}
	if enriched == nil {
		t.Fatal("MiniMax-M3 missing from the merged catalog")
	}
	if enriched.DisplayName != "MiniMax M3" || enriched.ContextLength <= 0 {
		t.Fatalf("enriched entry = %#v, want the static catalog metadata", enriched)
	}
	if enriched.Thinking == nil {
		t.Fatal("enriched entry lost the static thinking metadata")
	}
}

func TestFetchLobsterAIModelsFallsBackWithoutCredentials(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: "lobsterai-test", Provider: "lobsterai", Metadata: map[string]any{}}
	models := FetchLobsterAIModels(context.Background(), auth, &config.Config{})
	if len(models) != len(registry.GetLobsterAIModels()) {
		t.Fatalf("model count = %d, want the static catalog", len(models))
	}
}

func TestFetchLobsterAIModelsFallsBackOnFetchFailure(t *testing.T) {
	allowLoopbackBaseURLForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	models := FetchLobsterAIModels(context.Background(), lobsterAITestAuth(server.URL), &config.Config{})
	if len(models) != len(registry.GetLobsterAIModels()) {
		t.Fatalf("model count = %d, want the static catalog after a failed fetch", len(models))
	}
}

// collectLobsterAIStream runs ExecuteStream against an upstream fixture that
// replays body verbatim and returns the forwarded payloads plus any error chunk.
func collectLobsterAIStream(t *testing.T, body string) (string, error) {
	t.Helper()
	return collectLobsterAIStreamFor(t, body, sdktranslator.FormatClaude)
}
func collectLobsterAIStreamFor(t *testing.T, body string, format sdktranslator.Format) (string, error) {
	t.Helper()
	allowLoopbackBaseURLForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertLobsterAIUpstreamAuth(t, r)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	executor := NewLobsterAIExecutor(&config.Config{})
	auth := lobsterAITestAuth(server.URL)
	request := []byte(`{"model":"glm-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if format == sdktranslator.FormatOpenAIResponse {
		request = []byte(`{"model":"glm-5","input":"hi","stream":true}`)
	}
	result, errStream := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "glm-5",
		Payload: request,
	}, cliproxyexecutor.Options{
		SourceFormat:    format,
		ResponseFormat:  format,
		OriginalRequest: request,
		Stream:          true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream: %v", errStream)
	}

	var output bytes.Buffer
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		output.Write(chunk.Payload)
	}
	return output.String(), streamErr
}

// TestLobsterAIStreamClaudeTerminatorReachesTranslator covers the reported
// "upstream stream closed before message_stop" failure: the upstream [DONE]
// marker must reach the translator so Claude clients receive message_stop.
func TestLobsterAIStreamClaudeTerminatorReachesTranslator(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c1","model":"glm-5","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}`,
		"",
		`data: {"id":"c1","model":"glm-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"",
		`data: [DONE]`,
		"",
	}, "\n")

	output, streamErr := collectLobsterAIStream(t, body)
	if streamErr != nil {
		t.Fatalf("unexpected stream error: %v", streamErr)
	}
	if !strings.Contains(output, "message_stop") {
		t.Fatalf("Claude stream missing message_stop: %q", output)
	}
	if !strings.Contains(output, "content_block_delta") || !strings.Contains(output, "hi") {
		t.Fatalf("Claude stream missing the content delta: %q", output)
	}
}

// TestLobsterAIStreamClaudeCompletesWithoutUpstreamDone covers relays that close
// the SSE connection after finish_reason without sending [DONE].
func TestLobsterAIStreamClaudeCompletesWithoutUpstreamDone(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c2","model":"glm-5","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}`,
		"",
		`data: {"id":"c2","model":"glm-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"",
	}, "\n")

	output, streamErr := collectLobsterAIStream(t, body)
	if streamErr != nil {
		t.Fatalf("unexpected stream error: %v", streamErr)
	}
	if !strings.Contains(output, "message_stop") {
		t.Fatalf("completed Claude stream missing synthesized message_stop: %q", output)
	}
}

// TestLobsterAIStreamClaudeTruncatedFailsStream covers a clean EOF that never
// carried a finish_reason: the truncation must surface as an error instead of a
// silently unterminated Claude stream.
func TestLobsterAIStreamClaudeTruncatedFailsStream(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c3","model":"glm-5","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}`,
		"",
	}, "\n")

	output, streamErr := collectLobsterAIStream(t, body)
	if streamErr == nil {
		t.Fatalf("expected a truncation error, got none; output=%q", output)
	}
	if !strings.Contains(streamErr.Error(), "finish_reason") {
		t.Fatalf("truncation error = %q, want it to mention finish_reason", streamErr)
	}
	if strings.Contains(output, "message_stop") {
		t.Fatalf("truncated Claude stream must not synthesize message_stop: %q", output)
	}
}

func TestLobsterAIResponsesCleanEOF(t *testing.T) {
	const first = `data: {"id":"c4","model":"glm-5","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}` + "\n\n"
	const last = `data: {"id":"c4","model":"glm-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	output, err := collectLobsterAIStreamFor(t, first+last, sdktranslator.FormatOpenAIResponse)
	if err != nil || strings.Count(output, `"type":"response.completed"`) != 1 {
		t.Fatalf("completed stream: %s, err=%v", output, err)
	}
	output, err = collectLobsterAIStreamFor(t, first, sdktranslator.FormatOpenAIResponse)
	if err == nil || strings.Contains(output, "response.completed") {
		t.Fatalf("truncated stream: %s, err=%v", output, err)
	}
}

func TestAggregateLobsterAIStreamSurfacesDataErrorFrames(t *testing.T) {
	body := "data: {\"code\":40201,\"message\":\"免费额度已用完，请升级套餐\"}\n\n"
	_, _, errAggregate := aggregateLobsterAIStream(strings.NewReader(body), "glm-5")
	if errAggregate == nil {
		t.Fatal("aggregateLobsterAIStream swallowed a data-frame business error")
	}
	statusValue, ok := errAggregate.(interface{ StatusCode() int })
	if !ok || statusValue.StatusCode() != http.StatusPaymentRequired {
		t.Fatalf("status = %#v, want 402", errAggregate)
	}
	if scoped, okScoped := errAggregate.(interface{ IsCredentialScoped() bool }); !okScoped || !scoped.IsCredentialScoped() {
		t.Fatalf("error %T is not credential-scoped", errAggregate)
	}
	if retry, okRetry := errAggregate.(interface{ RetryAfter() *time.Duration }); !okRetry || retry.RetryAfter() == nil || *retry.RetryAfter() != 12*time.Hour {
		t.Fatalf("retryAfter = %#v, want 12h", errAggregate)
	}
}

func TestAggregateLobsterAIStreamSurfacesEventErrorFrame(t *testing.T) {
	body := "event: error\ndata: {\"message\":\"免费额度已用完，请升级套餐\"}\n\n"
	_, _, errAggregate := aggregateLobsterAIStream(strings.NewReader(body), "glm-5")
	if errAggregate == nil {
		t.Fatal("aggregateLobsterAIStream swallowed an event:error frame")
	}
	statusValue, ok := errAggregate.(interface{ StatusCode() int })
	if !ok || statusValue.StatusCode() != http.StatusPaymentRequired {
		t.Fatalf("status = %#v, want 402", errAggregate)
	}
}

func TestLobsterAIStreamErrorReadsNestedErrorCode(t *testing.T) {
	errFrame := lobsterAIStreamError([]byte(`data: {"error":{"code":40100,"message":"登录已过期"}}`), "glm-5")
	if errFrame == nil {
		t.Fatal("lobsterAIStreamError ignored a nested error.code frame")
	}
	statusValue, ok := errFrame.(interface{ StatusCode() int })
	if !ok || statusValue.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("status = %#v, want 401", errFrame)
	}
}

func TestLobsterAIStreamErrorKeepsRequestFaultsOffTheCredential(t *testing.T) {
	errFrame := lobsterAIStreamError([]byte(`data: {"code":40300,"message":"model not found"}`), "glm-5")
	if errFrame == nil {
		t.Fatal("lobsterAIStreamError ignored the unsupported-model frame")
	}
	statusValue, ok := errFrame.(interface{ StatusCode() int })
	if !ok || statusValue.StatusCode() != http.StatusBadRequest {
		t.Fatalf("status = %#v, want 400", errFrame)
	}
	if scoped, okScoped := errFrame.(interface{ IsRequestScoped() bool }); !okScoped || !scoped.IsRequestScoped() {
		t.Fatalf("error %T is not request-scoped", errFrame)
	}
}

func TestNormalizeLobsterAIToolChoice(t *testing.T) {
	dropped := []string{
		`{"model":"glm-5","tool_choice":"none"}`,
		`{"model":"glm-5","tool_choice":""}`,
		`{"model":"glm-5","tool_choice":"  "}`,
		`{"model":"glm-5","tool_choice":null}`,
	}
	for _, input := range dropped {
		got := string(normalizeLobsterAIToolChoice([]byte(input)))
		if !json.Valid([]byte(got)) || strings.Contains(got, "tool_choice") {
			t.Fatalf("normalize(%s) = %s, want tool_choice removed", input, got)
		}
	}
	kept := []string{
		`{"model":"glm-5","tool_choice":"auto"}`,
		`{"model":"glm-5","tool_choice":"required"}`,
		`{"model":"glm-5","tool_choice":{"type":"function","function":{"name":"lookup"}}}`,
	}
	for _, input := range kept {
		got := string(normalizeLobsterAIToolChoice([]byte(input)))
		if !json.Valid([]byte(got)) || !strings.Contains(got, `"tool_choice"`) {
			t.Fatalf("normalize(%s) = %s, want tool_choice preserved", input, got)
		}
	}
}

func TestAggregateLobsterAIStreamFallsBackToMessageContent(t *testing.T) {
	body := `data: {"id":"c6","model":"glm-5","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	aggregated, _, errAggregate := aggregateLobsterAIStream(strings.NewReader(body), "glm-5")
	if errAggregate != nil {
		t.Fatalf("aggregateLobsterAIStream: %v", errAggregate)
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if errUnmarshal := json.Unmarshal(aggregated, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal: %v", errUnmarshal)
	}
	if len(decoded.Choices) != 1 || decoded.Choices[0].Message.Content != "hello" {
		t.Fatalf("aggregated = %s, want message fallback content", aggregated)
	}
}

func TestLobsterAIExecuteStreamSurfacesEventError(t *testing.T) {
	body := "event: error\ndata: {\"message\":\"免费额度已用完，请升级套餐\"}\n\n"
	_, streamErr := collectLobsterAIStream(t, body)
	if streamErr == nil {
		t.Fatal("ExecuteStream swallowed an event:error frame")
	}
	statusValue, ok := streamErr.(interface{ StatusCode() int })
	if !ok || statusValue.StatusCode() != http.StatusPaymentRequired {
		t.Fatalf("status = %#v, want 402", streamErr)
	}
}

func TestLobsterAIExecutorClassifiesHTTPErrorEnvelope(t *testing.T) {
	allowLoopbackBaseURLForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":40201,"message":"额度不足"}`))
	}))
	defer server.Close()

	executor := NewLobsterAIExecutor(&config.Config{})
	auth := lobsterAITestAuth(server.URL)
	req := cliproxyexecutor.Request{
		Model:   "glm-5",
		Payload: []byte(`{"model":"glm-5","messages":[{"role":"user","content":"hi"}]}`),
	}
	_, errExecute := executor.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if errExecute == nil {
		t.Fatal("Execute accepted an upstream business error envelope")
	}
	statusValue, ok := errExecute.(interface{ StatusCode() int })
	if !ok || statusValue.StatusCode() != http.StatusPaymentRequired {
		t.Fatalf("status = %#v, want 402", errExecute)
	}
	if scoped, okScoped := errExecute.(interface{ IsCredentialScoped() bool }); !okScoped || !scoped.IsCredentialScoped() {
		t.Fatalf("error %T is not credential-scoped", errExecute)
	}
}

func TestLobsterAIControlFramesAndToolDisable(t *testing.T) {
	for _, line := range []string{`data: {"code":0,"message":"success"}`, `data: {"type":"ping"}`, `data: {"error":null}`, `data: {"error":false}`, `data: {"error":""}`} {
		if err := lobsterAIStreamError([]byte(line), "test"); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
	}
	if err := lobsterAIStreamErrorWithHint([]byte("data: upstream stopped"), "test", true); err == nil {
		t.Fatal("lost plain-text event error")
	}
	payload := normalizeLobsterAIToolChoice([]byte(`{"model":"test","tool_choice":" NONE ","tools":[{}],"parallel_tool_calls":true}`))
	if string(payload) != `{"model":"test"}` {
		t.Fatalf("tool disable: %s", payload)
	}
}

func TestLobsterAIMessageKeepsReasoningAndCalls(t *testing.T) {
	body := `data: {"choices":[{"message":{"role":"assistant","reasoning_content":"plan","tool_calls":[{"id":"a","type":"function","function":{"name":"first","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"second","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	got, _, err := aggregateLobsterAIStream(strings.NewReader(body), "model")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"reasoning_content":"plan"`, `"name":"first"`, `"name":"second"`} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("missing %s: %s", want, got)
		}
	}
}
func TestLobsterAIQuotaClassification(t *testing.T) {
	hint := 45 * time.Second
	for _, tc := range []struct {
		status int
		body   string
		want   int
	}{{429, `{"message":"Minute quota exceeded"}`, 429}, {403, `permission denied`, 403}, {400, "额度不足", 402}, {429, `{"error":{"code":"40201"}}`, 402}} {
		upstream := helps.UpstreamStatusError{Code: tc.status, Msg: tc.body}.WithRetryAfter(&hint)
		err := classifyLobsterAIUpstreamError(upstream)
		got, ok := err.(statusErr)
		if !ok || got.code != tc.want || got.retryAfter == nil || (tc.want == 429 && *got.retryAfter != hint) {
			t.Fatalf("%s: %#v", tc.body, err)
		}
	}
}
