package executor

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexAutoExecutorExecuteStreamHTTPToWebsocketsTranslatesPayload(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()

		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read ws message: %v", errRead)
			return
		}
		captured <- bytes.Clone(payload)

		events := [][]byte{
			[]byte(`{"type":"response.created","response":{"id":"resp-1","model":"gpt-5.4","status":"in_progress"}}`),
			[]byte(`{"type":"response.output_text.delta","delta":"hello"}`),
			[]byte(`{"type":"response.completed","response":{"id":"resp-1","model":"gpt-5.4","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`),
		}
		for _, ev := range events {
			if errWrite := conn.WriteMessage(websocket.TextMessage, ev); errWrite != nil {
				t.Errorf("write ws event: %v", errWrite)
				return
			}
		}
	}))
	defer server.Close()

	cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}}
	autoExec := NewCodexAutoExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:       "codex-http-to-ws",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "sk-test",
			"base_url": server.URL,
		},
		Metadata: map[string]any{
			"http_to_websockets": true,
		},
	}

	chatReq := []byte(`{"model":"gpt-5.4(high)","stream":true,"stream_options":{"include_usage":true},"prompt_cache_retention":"24h","safety_identifier":"u1","previous_response_id":"resp-old","messages":[{"role":"user","content":"say hello"}]}`)
	result, err := autoExec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gpt-5.4(high)",
		Payload: chatReq,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: chatReq,
		Stream:          true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	var outBuf bytes.Buffer
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		outBuf.Write(chunk.Payload)
	}

	select {
	case wsBody := <-captured:
		if got := gjson.GetBytes(wsBody, "type").String(); got != "response.create" {
			t.Fatalf("ws type = %q, want response.create; body=%s", got, wsBody)
		}
		if got := gjson.GetBytes(wsBody, "model").String(); got != "gpt-5.4" {
			t.Fatalf("ws model = %q, want gpt-5.4; body=%s", got, wsBody)
		}
		if !gjson.GetBytes(wsBody, "input").IsArray() {
			t.Fatalf("expected translated responses input array, got body=%s", wsBody)
		}
		if gjson.GetBytes(wsBody, "messages").Exists() {
			t.Fatalf("untranslated chat messages must not be sent upstream: %s", wsBody)
		}
		for _, stripped := range []string{"previous_response_id", "prompt_cache_retention", "safety_identifier", "stream_options"} {
			if gjson.GetBytes(wsBody, stripped).Exists() {
				t.Fatalf("expected %s to be stripped for HTTP caller: %s", stripped, wsBody)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream websocket payload")
	}

	if !strings.Contains(outBuf.String(), "hello") {
		t.Fatalf("expected translated OpenAI Chat SSE output containing 'hello', got %q", outBuf.String())
	}
}

func TestCodexWebsocketsExecuteStreamPreservesPreviousResponseIDForDownstreamWS(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read ws message: %v", errRead)
			return
		}
		captured <- bytes.Clone(payload)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-2","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
	}))
	defer server.Close()

	exec := NewCodexWebsocketsExecutor(&config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}})
	auth := &cliproxyauth.Auth{ID: "ws-downstream", Provider: "codex", Attributes: map[string]string{"api_key": "sk-test", "base_url": server.URL}}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	result, err := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gpt-5-codex",
		Payload: []byte(`{"model":"gpt-5-codex","previous_response_id":"resp-1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("codex"), Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error: %v", chunk.Err)
		}
	}
	select {
	case wsBody := <-captured:
		if got := gjson.GetBytes(wsBody, "previous_response_id").String(); got != "resp-1" {
			t.Fatalf("previous_response_id = %q, want resp-1", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ws payload")
	}
}

func TestParseCodexWebsocketErrorWithCooling_HTTPParityAndHeaders(t *testing.T) {
	t.Run("non-429 usage_limit_reached promotes to 429 and exposes Retry-After from body", func(t *testing.T) {
		payload := []byte(`{"type":"error","status":400,"error":{"type":"usage_limit_reached","resets_in_seconds":120,"message":"quota reached"}}`)
		err, ok := parseCodexWebsocketErrorWithCooling(payload, false)
		if !ok || err == nil {
			t.Fatalf("parseCodexWebsocketErrorWithCooling() = (%v, %v), want error", err, ok)
		}
		se, ok := err.(statusErrWithHeaders)
		if !ok {
			t.Fatalf("err type = %T, want statusErrWithHeaders", err)
		}
		if se.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", se.StatusCode())
		}
		if se.RetryAfter() == nil || *se.RetryAfter() != 120*time.Second {
			t.Fatalf("RetryAfter() = %v, want 120s", se.RetryAfter())
		}
		if !se.IsCredentialScoped() {
			t.Fatal("expected credentialScoped=true when modelLevelCooling=false")
		}
		if got := se.Headers().Get("Retry-After"); got != "120" {
			t.Fatalf("Headers().Get(Retry-After) = %q, want 120", got)
		}
	})

	t.Run("subscription_sharing_usage_limit_exceeded promotes to 429 and stays credential-scoped with modelLevelCooling", func(t *testing.T) {
		payload := []byte(`{"type":"error","status":403,"error":{"code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":300,"message":"shared usage limit exceeded"}}`)
		err, ok := parseCodexWebsocketErrorWithCooling(payload, true)
		if !ok || err == nil {
			t.Fatalf("parseCodexWebsocketErrorWithCooling() = (%v, %v), want error", err, ok)
		}
		se := err.(statusErrWithHeaders)
		if se.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", se.StatusCode())
		}
		if !se.IsCredentialScoped() {
			t.Fatal("expected credentialScoped=true even with modelLevelCooling=true")
		}
		if se.RetryAfter() == nil || *se.RetryAfter() != 300*time.Second {
			t.Fatalf("RetryAfter() = %v, want 300s", se.RetryAfter())
		}
		if got := se.Headers().Get("Retry-After"); got != "300" {
			t.Fatalf("Headers().Get(Retry-After) = %q, want 300", got)
		}
	})

	t.Run("non-429 transient capacity error promotes to 429 with transientRateLimit and header Retry-After", func(t *testing.T) {
		payload := []byte(`{"type":"error","status":503,"headers":{"Retry-After":"17"},"error":{"code":"server_is_overloaded","message":"server is overloaded"}}`)
		err, ok := parseCodexWebsocketErrorWithCooling(payload, false)
		if !ok || err == nil {
			t.Fatalf("parseCodexWebsocketErrorWithCooling() = (%v, %v), want error", err, ok)
		}
		se := err.(statusErrWithHeaders)
		if se.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", se.StatusCode())
		}
		if !se.IsTransientRateLimit() {
			t.Fatal("expected transientRateLimit=true")
		}
		if se.RetryAfter() == nil || *se.RetryAfter() != 17*time.Second {
			t.Fatalf("RetryAfter() = %v, want 17s", se.RetryAfter())
		}
		if got := se.Headers().Get("Retry-After"); got != "17" {
			t.Fatalf("Headers().Get(Retry-After) = %q, want 17", got)
		}
	})

	t.Run("statusErrWithHeaders merges statusErr Retry-After without overwriting explicit upstream header", func(t *testing.T) {
		d := 45 * time.Second
		withExplicit := statusErrWithHeaders{
			statusErr: statusErr{code: 429, retryAfter: &d},
			headers:   http.Header{"Retry-After": []string{"10"}, "X-Req": []string{"abc"}},
		}
		if got := withExplicit.Headers().Get("Retry-After"); got != "10" {
			t.Fatalf("explicit Retry-After = %q, want 10", got)
		}
		if got := withExplicit.Headers().Get("X-Req"); got != "abc" {
			t.Fatalf("X-Req = %q, want abc", got)
		}

		withoutExplicit := statusErrWithHeaders{
			statusErr: statusErr{code: 429, retryAfter: &d},
			headers:   http.Header{"X-Req": []string{"abc"}},
		}
		if got := withoutExplicit.Headers().Get("Retry-After"); got != "45" {
			t.Fatalf("merged Retry-After = %q, want 45", got)
		}
		if got := withoutExplicit.Headers().Get("X-Req"); got != "abc" {
			t.Fatalf("X-Req = %q, want abc", got)
		}
	})
}
