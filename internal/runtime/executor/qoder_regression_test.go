package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestQoderNativeCallsAndReasoning(t *testing.T) {
	e := NewQoderExecutor(nil)
	raw := `data: {"body":{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"b","function":{"name":"g","arguments":"{}"}},{"index":0,"id":"a","function":{"name":"f","arguments":"{"}}]}}]}}
data: {"body":{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}}`
	payload, err := e.parseQoderSSEToCompletion([]byte(raw), "m")
	if err != nil || qoderCompletionEmpty(payload) || gjson.GetBytes(payload, "choices.0.message.tool_calls.0.function.arguments").String() != "{}" || gjson.GetBytes(payload, "choices.0.message.tool_calls.1.id").String() != "b" {
		t.Fatalf("%s: %v", payload, err)
	}
	if qoderCompletionEmpty([]byte(`{"choices":[{"message":{"reasoning_content":"reason"}}]}`)) {
		t.Fatal("reasoning lost")
	}
}
func TestQoderCatalogDefaultAndIsolation(t *testing.T) {
	catalog := fetchQoderModelCatalog(gjson.Parse(`[{"key":"test-fixture","context_config":{"small":{"token_count":32},"large":{"is_default":true,"token_count":128}}}]`), 1)
	if len(catalog.Models) != 1 || catalog.Models[0].ContextLength != 128 {
		t.Fatalf("bad window: %+v", catalog)
	}
	cp := cloneQoderModelCatalog(catalog)
	cp.Models[0].ContextWindows[0] = 1
	if catalog.Models[0].ContextWindows[0] != 32 {
		t.Fatal("aliased snapshot")
	}
}
func TestQoderBootstrapBound(t *testing.T) {
	e := NewQoderExecutor(nil)
	_, _, err := e.qoderReadStreamBootstrap(cliproxyexecutor.Request{}, &http.Response{Body: io.NopCloser(strings.NewReader(strings.Repeat(": ping\n", 4097)))})
	if err == nil || !strings.Contains(err.Error(), "bootstrap limit") {
		t.Fatalf("missing bound: %v", err)
	}
}
func TestQoderTerminalOrderingAndCancellation(t *testing.T) {
	const tool = `data: {"body":{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"f\",\"arguments\":{}}</tool_call><tool_call>{\"name\":\"g\",\"arguments\":{}}</tool_call>"}}]}}` + "\n"
	const stop = `data: {"body":{"choices":[{"delta":{},"finish_reason":"stop"}]}}` + "\n"
	const text = `data: {"body":{"choices":[{"delta":{"content":"x"}}]}}` + "\n"
	const failure = `data: {"body":{"error":{"message":"failed"}}}` + "\n"
	for _, tc := range []struct{ name, lines string }{{"tools", tool + stop}, {"error", text + failure}, {"cancel", strings.Repeat(text, 128)}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e := NewQoderExecutor(nil)
			f := sdktranslator.FromString("openai")
			released := make(chan struct{})
			req := cliproxyexecutor.Request{Model: "m"}
			resp := &http.Response{Body: io.NopCloser(strings.NewReader(tc.lines))}
			stream := e.streamQoderResponse(ctx, nil, resp, req, cliproxyexecutor.Options{}, []byte(`{"tools":[{"type":"function","function":{"name":"f"}},{"type":"function","function":{"name":"g"}}]}`), f, f, "m", "m", "scope", helps.NewUsageReporter(ctx, "qoder", "m", nil), nil, nil, func() { close(released) })
			if tc.name == "cancel" {
				<-stream.Chunks
				cancel()
				select {
				case <-released:
				case <-time.After(2 * time.Second):
					t.Fatal("sender blocked")
				}
				return
			}
			var nerr, nfinish, ncalls int
			for chunk := range stream.Chunks {
				if chunk.Err != nil {
					nerr++
					continue
				}
				line := strings.TrimSpace(strings.TrimPrefix(string(chunk.Payload), "data:"))
				ncalls += len(gjson.Get(line, "choices.0.delta.tool_calls").Array())
				if reason := gjson.Get(line, "choices.0.finish_reason").String(); reason != "" {
					nfinish++
					if ncalls != 2 || reason != "tool_calls" {
						t.Fatalf("premature finish: %s, calls=%d", line, ncalls)
					}
				}
			}
			if tc.name == "tools" && (nfinish != 1 || nerr != 0 || ncalls != 2) || tc.name == "error" && (nerr != 1 || nfinish != 0) {
				t.Fatalf("calls=%d finish=%d errors=%d", ncalls, nfinish, nerr)
			}
		})
	}
}
