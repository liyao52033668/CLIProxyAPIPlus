package helps

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// anthropicOnlyContentBlockTypes are Claude Code content block types that only
// Anthropic itself accepts. Claude Code 2.1.323 with the
// mid-conversation-tool-changes beta emits tool_addition/tool_removal blocks in
// assistant history when an MCP server reconnects mid-session; Anthropic
// accepts them, while Anthropic-compatible third-party upstreams (for example
// Kimi for Coding) answer 400.
var anthropicOnlyContentBlockTypes = map[string]struct{}{
	"tool_addition": {},
	"tool_removal":  {},
}

// IsNativeAnthropicUpstream reports whether the request is bound for Anthropic
// itself, where the native-only block types are valid.
func IsNativeAnthropicUpstream(baseURL string) bool {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return false
	}
	parsed, errParse := url.Parse(raw)
	if errParse != nil || parsed.Host == "" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "anthropic.com" || strings.HasSuffix(host, ".anthropic.com")
}

// DropAnthropicOnlyContentBlocks removes the block types that only Anthropic
// accepts from every message's content array. It is a no-op for native
// Anthropic upstreams, where the blocks are meaningful and must be forwarded.
//
// The blocks are dropped rather than translated: they describe a tool-set change
// that the replacement upstream cannot honour, and leaving them in place fails
// the whole request.
func DropAnthropicOnlyContentBlocks(body []byte, baseURL string) []byte {
	if IsNativeAnthropicUpstream(baseURL) {
		return body
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}

	out := body
	changed := false
	index := 0
	messages.ForEach(func(_, message gjson.Result) bool {
		content := message.Get("content")
		messageIndex := index
		index++
		if !content.IsArray() {
			return true
		}
		kept := make([]string, 0, len(content.Array()))
		dropped := false
		content.ForEach(func(_, part gjson.Result) bool {
			if _, native := anthropicOnlyContentBlockTypes[strings.TrimSpace(part.Get("type").String())]; native {
				dropped = true
				return true
			}
			kept = append(kept, part.Raw)
			return true
		})
		if !dropped {
			return true
		}
		if len(kept) == 0 {
			// A message that existed only to carry a tool-set change: replace
			// with a minimal valid text block so the turn count and role order
			// stay intact. An empty string is rejected by strict upstreams.
			if updated, errSet := sjson.SetRawBytes(out, "messages."+strconv.Itoa(messageIndex)+".content", []byte(`[{"type":"text","text":""}]`)); errSet == nil {
				out = updated
				changed = true
			}
			return true
		}
		if updated, errSet := sjson.SetRawBytes(out, "messages."+strconv.Itoa(messageIndex)+".content", []byte("["+strings.Join(kept, ",")+"]")); errSet == nil {
			out = updated
			changed = true
		}
		return true
	})
	if !changed {
		return body
	}
	return out
}
