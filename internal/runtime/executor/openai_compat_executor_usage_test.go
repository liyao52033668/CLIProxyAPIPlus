package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

func assertStreamUsage(t *testing.T, capture *multiProviderUsageCapture, tokens int64, failed bool) {
	t.Helper()
	record := capture.await(t)
	if record.Detail.TotalTokens != tokens || record.Failed != failed {
		t.Fatalf("got tokens=%d failed=%t, want tokens=%d failed=%t", record.Detail.TotalTokens, record.Failed, tokens, failed)
	}
	// Wait for the dispatcher to process all records queued before stream closure.
	if err := coreusage.DefaultManager().WithDispatchPaused(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(capture.records) != 0 {
		t.Fatal("more than one usage record for a single request")
	}
}

func TestCompatStreamUsageOutcome(t *testing.T) {
	const partial = `data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"content":"hello"}}],"usage":{"prompt_tokens":2,"total_tokens":2}}` + "\n\n"
	const final = `data: {"id":"c","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":5,"total_tokens":7}}` + "\n\n"
	const done = "data: [DONE]\n\n"
	const broken = `{"error":{"message":"upstream error"}}` + "\n"
	for _, tc := range []struct {
		name, body        string
		tokens            int64
		failed, aggregate bool
	}{
		{"latest", partial + final + done, 7, false, false},
		{"zero", `data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n" + done, 0, false, false},
		{"jsonError", broken, 0, true, false},
		{"partialError", partial + broken, 2, true, false},
		{"aggregateLatest", partial + final + done, 7, false, true},
		{"aggregateError", partial + broken, 2, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			capture := registerMultiProviderCapture(t.Name())
			ctx := coreusage.WithRequestedModelAlias(t.Context(), t.Name())
			e := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
			auth := &cliproxyauth.Auth{Provider: "openai-compatibility", Attributes: map[string]string{"base_url": server.URL + "/v1", "api_key": "test-key"}}
			req := cliproxyexecutor.Request{Model: "m", Payload: []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: !tc.aggregate}
			if tc.aggregate {
				_, err := e.executeChatCompletionsViaForcedStream(ctx, auth, req, opts)
				if (err != nil) != tc.failed {
					t.Fatalf("aggregate error: %v", err)
				}
			} else {
				res, err := e.ExecuteStream(ctx, auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				var failed bool
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						failed = true
					}
				}
				if failed != tc.failed {
					t.Fatalf("stream failed=%t, want %t", failed, tc.failed)
				}
			}
			assertStreamUsage(t, capture, tc.tokens, tc.failed)
		})
	}
}

func TestCompatStreamUsageCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"hello"}}],"usage":{"prompt_tokens":3,"total_tokens":3}}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	capture := registerMultiProviderCapture(t.Name())
	ctx, cancel := context.WithCancel(coreusage.WithRequestedModelAlias(t.Context(), t.Name()))
	defer cancel()
	e := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
	auth := &cliproxyauth.Auth{Provider: "openai-compatibility", Attributes: map[string]string{"base_url": server.URL + "/v1", "api_key": "test-key"}}
	res, err := e.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "m", Payload: []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	if chunk, ok := <-res.Chunks; !ok || chunk.Err != nil {
		t.Fatalf("expected first chunk, got %v", chunk.Err)
	}
	cancel()
	for range res.Chunks {
	}
	assertStreamUsage(t, capture, 3, true)
}

func TestGeminiVertexStreamUsageOutcome(t *testing.T) {
	for _, provider := range []string{"gemini", "vertex"} {
		t.Run(provider, func(t *testing.T) {
			capture := registerMultiProviderCapture(t.Name())
			ctx := coreusage.WithRequestedModelAlias(t.Context(), t.Name())
			reporter := helps.NewUsageReporter(ctx, provider, "gemini-2.5-flash", &cliproxyauth.Auth{Provider: provider})
			body := `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":5,"totalTokenCount":8}}` + "\n\n"
			out := runGeminiSSEStream(ctx, geminiSSEStreamConfig{cfg: &config.Config{}, identifier: provider, body: io.NopCloser(strings.NewReader(body)), from: sdktranslator.FormatGemini, to: sdktranslator.FormatGemini, model: "gemini-2.5-flash", reporter: reporter})
			for chunk := range out {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
			assertStreamUsage(t, capture, 8, false)
		})
	}
}
