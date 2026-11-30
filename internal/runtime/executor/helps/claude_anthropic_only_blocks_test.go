package helps

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestIsNativeAnthropicUpstream(t *testing.T) {
	for _, tc := range []struct {
		baseURL string
		want    bool
	}{
		{"https://api.anthropic.com", true},
		{"https://api.anthropic.com/", true},
		{"https://ANTHROPIC.com", true},
		{"", false},
		{"https://api.kimi.ai/coding", false},
		{"https://notanthropic.com", false},
		{"https://anthropic.com.evil.example", false},
	} {
		if got := IsNativeAnthropicUpstream(tc.baseURL); got != tc.want {
			t.Errorf("IsNativeAnthropicUpstream(%q) = %v, want %v", tc.baseURL, got, tc.want)
		}
	}
}

func TestDropAnthropicOnlyContentBlocksRemovesToolSetChanges(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"text","text":"ok"},{"type":"tool_addition","tools":[]}]},
		{"role":"user","content":[{"type":"tool_removal","tools":[]}]},
		{"role":"user","content":[{"type":"text","text":"next"}]}
	]}`)

	out := DropAnthropicOnlyContentBlocks(body, "https://api.kimi.ai/coding")

	for i, message := range gjson.GetBytes(out, "messages").Array() {
		content := message.Get("content")
		if !content.IsArray() {
			continue
		}
		content.ForEach(func(_, part gjson.Result) bool {
			switch part.Get("type").String() {
			case "tool_addition", "tool_removal":
				t.Errorf("messages.%d still carries %q", i, part.Get("type").String())
			}
			return true
		})
	}
	// The turn count and the surviving text block are preserved.
	if got := len(gjson.GetBytes(out, "messages").Array()); got != 4 {
		t.Fatalf("message count = %d, want 4", got)
	}
	if got := gjson.GetBytes(out, "messages.1.content.0.text").String(); got != "ok" {
		t.Fatalf("surviving text = %q, want ok", got)
	}
}

func TestDropAnthropicOnlyContentBlocksKeepsThemForAnthropic(t *testing.T) {
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_addition","tools":[]}]}]}`)
	out := DropAnthropicOnlyContentBlocks(body, "https://api.anthropic.com")
	if !gjson.GetBytes(out, "messages.0.content.0.type").Exists() {
		t.Fatal("native Anthropic upstreams must keep tool_addition blocks")
	}
	if got := gjson.GetBytes(out, "messages.0.content.0.type").String(); got != "tool_addition" {
		t.Fatalf("block type = %q, want tool_addition preserved", got)
	}
}

func TestDropAnthropicOnlyContentBlocksLeavesOtherBodiesUntouched(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"plain string"}]}`)
	out := DropAnthropicOnlyContentBlocks(body, "https://api.kimi.ai/coding")
	if string(out) != string(body) {
		t.Fatalf("body changed: %s", out)
	}
}
