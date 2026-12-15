package executor

import (
	"encoding/json"
	"errors"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/tidwall/gjson"
)

func TestQoderExecutorBuildQoderRequestBody_BusinessModelKeyAndDefaults(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":1234,"reasoning_effort":"high"}`), "qwen3.7-max", qoderModelContract{DisplayName: "Qwen3.7-Max", IsVL: true, MaxInputTokens: 200000, Efforts: "low,medium,high,xhigh", DefaultEffort: "medium"})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "business.model_key").String(); got != "qwen3.7-max" {
		t.Fatalf("business.model_key = %q", got)
	}
	if got := gjson.GetBytes(data, "model_config.display_name").String(); got != "Qwen3.7-Max" {
		t.Fatalf("display_name = %q", got)
	}
	if got := gjson.GetBytes(data, "model_config.is_vl").Bool(); !got {
		t.Fatal("is_vl = false, want true")
	}
	if got := gjson.GetBytes(data, "parameters.max_tokens").Int(); got != 1234 {
		t.Fatalf("max_tokens = %d, want 1234", got)
	}
	if got := gjson.GetBytes(data, "reasoning_effort").String(); got != "high" {
		t.Fatalf("reasoning_effort = %q, want high", got)
	}
	if got := gjson.GetBytes(data, "session_id").String(); got == "" {
		t.Fatal("expected stable session_id")
	}
}

func TestQoderExecutorBuildQoderRequestBody_ReasoningEffortNormalization(t *testing.T) {
	contract := qoderModelContract{Efforts: "low,high,max", DefaultEffort: "max"}
	if got := qoderNormalizeReasoningEffort("medium", contract); got != "high" {
		t.Fatalf("normalized medium = %q, want high", got)
	}
	if got := qoderNormalizeReasoningEffort("xhigh", contract); got != "max" {
		t.Fatalf("normalized xhigh = %q, want max (default bias)", got)
	}
	if got := qoderNormalizeReasoningEffort("none", contract); got != "none" {
		t.Fatalf("normalized none = %q, want none", got)
	}
	if got := qoderNormalizeReasoningEffort("weird", contract); got != "max" {
		t.Fatalf("normalized weird = %q, want default", got)
	}
}

func TestQoderExecutorBuildQoderRequestBody_ToolResultTrimming(t *testing.T) {
	keep := 20
	tail := 1
	e := NewQoderExecutor(&config.Config{Qoder: config.QoderConfig{ToolResultKeepChars: &keep, ToolResultKeepTail: &tail}})
	long := strings.Repeat("x", 600)
	payload, _ := json.Marshal(map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "tool", "name": "t", "tool_call_id": "c1", "content": long},
			map[string]any{"role": "tool", "name": "t", "tool_call_id": "c2", "content": long},
		},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "t"}}},
	})
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	first := gjson.GetBytes(data, "messages.1.content").String()
	second := gjson.GetBytes(data, "messages.2.content").String()
	if !strings.Contains(first, "已省略中间内容") {
		t.Fatalf("first tool result not trimmed: %q", first)
	}
	if strings.Contains(second, "已省略中间内容") {
		t.Fatalf("latest tool result should stay intact: %q", second)
	}
}

func TestQoderExecutorBuildQoderRequestBody_StructuredHistoryWhitelist(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"t","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","name":"t","content":"ok"}],"tools":[{"type":"function","function":{"name":"t"}}]}`)
	bodyUnknown := e.buildQoderRequestBody(payload, "unknown-model", qoderModelContract{})
	if gjson.GetBytes(mustMarshalJSON(t, bodyUnknown), "messages.1.tool_calls").Exists() {
		t.Fatal("non-whitelisted model should use text tool history")
	}
	badPayload := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","tool_calls":[{"id":"","type":"function","function":{"name":"t","arguments":"{}"}}]},{"role":"tool","tool_call_id":"","name":"t","content":"ok"}],"tools":[{"type":"function","function":{"name":"t"}}]}`)
	bodyMissing := e.buildQoderRequestBody(badPayload, "qwen3.7-max", qoderModelContract{})
	if gjson.GetBytes(mustMarshalJSON(t, bodyMissing), "messages.1.tool_calls").Exists() {
		t.Fatal("missing tool ids should fallback to text history")
	}
	bodyKnown := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	if got := gjson.GetBytes(mustMarshalJSON(t, bodyKnown), "messages.1.tool_calls.0.id").String(); got != "c1" {
		t.Fatalf("whitelisted structured history lost tool call id: %q", got)
	}
}

func TestQoderExecutorBuildQoderRequestBody_KeepsImageParts(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{IsVL: true})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.0.content.1.type").String(); got != "image_url" {
		t.Fatalf("image part type = %q, want image_url", got)
	}
	if got := gjson.GetBytes(data, "messages.0.content.1.image_url.url").String(); got != "https://example.com/a.png" {
		t.Fatalf("image url = %q", got)
	}
}

func TestQoderExecutorParseLeakedToolCalls(t *testing.T) {
	text := "[assistant 请求调用工具]\n[{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"Paris\\\"}\"}]"
	calls, clean, ok := helps.QoderRecoveredToolCalls(text, map[string]struct{}{"get_weather": {}})
	if !ok || len(calls) != 1 || strings.TrimSpace(clean) != "" {
		t.Fatalf("recovery = %v %q %v", calls, clean, ok)
	}
	prose := "The [assistant 请求调用工具] marker is used by the gateway."
	if _, _, recovered := helps.QoderRecoveredToolCalls(prose, map[string]struct{}{"get_weather": {}}); recovered {
		t.Fatal("prose must not be recovered as tool calls")
	}
}

func TestQoderExecutorStreamLeakGuard_ReleasesFalseAlarm(t *testing.T) {
	g := helps.NewQoderStreamLeakGuard(map[string]struct{}{"t": {}})
	chunk := []byte(`{"choices":[{"index":0,"delta":{"content":"[assistant 请"}}]}`)
	if _, buffered := g.Observe(chunk); !buffered {
		t.Fatal("expected marker prefix to be held")
	}
	chunk2 := []byte(`{"choices":[{"index":0,"delta":{"content":"普通文本"}}]}`)
	out, buffered := g.Observe(chunk2)
	if !buffered || string(out) == "" {
		t.Fatalf("false alarm should release text, got out=%q buffered=%v", out, buffered)
	}
}

func TestQoderClassifyQueueError(t *testing.T) {
	err := qoderClassifyError(http.StatusForbidden, `{"code":"10605","isQueued":true,"retryAfterSeconds":30,"queueType":"p1","serviceAvailable":false}`)
	var se statusErr
	if !errors.As(err, &se) {
		t.Fatalf("expected statusErr, got %T", err)
	}
	if se.StatusCode() != http.StatusServiceUnavailable || se.RetryAfter() == nil || se.RetryAfter().Seconds() != 30 {
		t.Fatalf("queue classify = %d %v", se.StatusCode(), se.RetryAfter())
	}
	if se.IsRequestScoped() || !se.IsTransientTransport() {
		t.Fatalf("queue flags: scoped=%v transport=%v", se.IsRequestScoped(), se.IsTransientTransport())
	}
	rej := qoderClassifyError(http.StatusBadRequest, `{"code":"provider_error","message":"Cannot find model"}`)
	var rejSE statusErr
	if !errors.As(rej, &rejSE) || !rejSE.IsRequestScoped() {
		t.Fatalf("model rejection should be request scoped, got %v", rej)
	}
}

func TestQoderExecutorBuildQoderRequestBody_SessionStableAcrossTurns(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	first := mustMarshalJSON(t, e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hello"}]}`), "qwen3.7-max", qoderModelContract{}))
	second := mustMarshalJSON(t, e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"more"}]}`), "qwen3.7-max", qoderModelContract{}))
	if got, want := gjson.GetBytes(first, "session_id").String(), gjson.GetBytes(second, "session_id").String(); got != want {
		t.Fatalf("session_id changed across turns: %q vs %q", got, want)
	}
	if got, want := gjson.GetBytes(first, "chat_record_id").String(), gjson.GetBytes(second, "chat_record_id").String(); got == want {
		t.Fatalf("chat_record_id should change per turn, both %q", got)
	}
}
