package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

func TestNormalizeGeminiSSEFrame(t *testing.T) {
	t.Run("unwraps single-element error array and compacts multiline JSON", func(t *testing.T) {
		in := []byte("[\n  {\n    \"error\": {\n      \"code\": 429,\n      \"status\": \"RESOURCE_EXHAUSTED\"\n    }\n  }\n]")
		got := normalizeGeminiSSEFrame(in)
		if string(got) != `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}` {
			t.Fatalf("normalizeGeminiSSEFrame() = %q", string(got))
		}
	})

	t.Run("returns nil for non-object", func(t *testing.T) {
		if got := normalizeGeminiSSEFrame([]byte(`[1, 2]`)); got != nil {
			t.Fatalf("normalizeGeminiSSEFrame(array) = %q, want nil", string(got))
		}
		if got := normalizeGeminiSSEFrame([]byte(`"hello"`)); got != nil {
			t.Fatalf("normalizeGeminiSSEFrame(string) = %q, want nil", string(got))
		}
	})
}

func TestGeminiInBandError_ExtractsRetryDelayOn429(t *testing.T) {
	t.Run("in-band 429 with RetryInfo populates RetryAfter", func(t *testing.T) {
		payload := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"18s"}]}}`)
		se, ok := geminiInBandError(payload)
		if !ok {
			t.Fatal("expected in-band error match")
		}
		if se.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", se.StatusCode())
		}
		if se.RetryAfter() == nil || *se.RetryAfter() != 18*time.Second {
			t.Fatalf("RetryAfter() = %v, want 18s", se.RetryAfter())
		}
	})

	t.Run("in-band response.error with RPC code 8 and ErrorInfo quotaResetDelay", func(t *testing.T) {
		payload := []byte(`{"response":{"error":{"code":8,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"32s"}}]}}}`)
		se, ok := geminiInBandError(payload)
		if !ok {
			t.Fatal("expected in-band error match")
		}
		if se.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", se.StatusCode())
		}
		if se.RetryAfter() == nil || *se.RetryAfter() != 32*time.Second {
			t.Fatalf("RetryAfter() = %v, want 32s", se.RetryAfter())
		}
	})

	t.Run("payload with candidates is not treated as in-band error", func(t *testing.T) {
		payload := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}],"error":{"code":500}}`)
		if _, ok := geminiInBandError(payload); ok {
			t.Fatal("expected payload with candidates to be ignored")
		}
	})

	t.Run("invalid JSON is ignored", func(t *testing.T) {
		if _, ok := geminiInBandError([]byte(`{"error":`)); ok {
			t.Fatal("expected invalid JSON to be ignored")
		}
	})
}

func TestGeminiVertexExecutorExecuteStream_SharedSSELoopParity(t *testing.T) {
	t.Run("vertex API-key stream detects truncation for FormatOpenAI without finishReason", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]}}]}\n\n"))
		}))
		defer server.Close()

		exec := NewGeminiVertexExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			Provider: "vertex",
			Attributes: map[string]string{
				"api_key":  "vertex-key",
				"base_url": server.URL,
			},
		}
		res, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"model":"gemini-2.5-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true})
		if err != nil {
			t.Fatalf("ExecuteStream() error = %v", err)
		}

		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		if gotErr == nil || !strings.Contains(gotErr.Error(), "finishReason") {
			t.Fatalf("stream error = %v, want finishReason truncation error", gotErr)
		}
	})

	t.Run("gemini stream surfaces in-band 429 retry delay from multiline SSE frame", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: [{\n" +
				"data:   \"error\": {\n" +
				"data:     \"code\": 429,\n" +
				"data:     \"status\": \"RESOURCE_EXHAUSTED\",\n" +
				"data:     \"details\": [{\"@type\": \"type.googleapis.com/google.rpc.RetryInfo\", \"retryDelay\": \"22s\"}]\n" +
				"data:   }\n" +
				"data: }]\n\n"))
		}))
		defer server.Close()

		exec := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			Provider: "gemini",
			Attributes: map[string]string{
				"api_key":  "gem-key",
				"base_url": server.URL,
			},
		}
		res, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, Stream: true})
		if err != nil {
			t.Fatalf("ExecuteStream() error = %v", err)
		}

		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		se, ok := gotErr.(statusErr)
		if !ok {
			t.Fatalf("stream error = %#v, want statusErr", gotErr)
		}
		if se.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", se.StatusCode())
		}
		if se.RetryAfter() == nil || *se.RetryAfter() != 22*time.Second {
			t.Fatalf("RetryAfter() = %v, want 22s", se.RetryAfter())
		}
	})
}
