package common

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type claudeTopLevelSystemItemsContextKey struct{}

// WithClaudeTopLevelSystemItems pins, for one request, whether every
// system-level message becomes a top-level Claude system block instead of an
// in-place role=system turn. The executor sets it before translation when
// model compatibility, wire policy, or local token counting requires the
// top-level path.
func WithClaudeTopLevelSystemItems(ctx context.Context, topLevel bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, claudeTopLevelSystemItemsContextKey{}, topLevel)
}

// ClaudeTopLevelSystemItemsFor returns the value pinned in ctx or, when ctx
// carries none, whether modelName rejects mid-conversation role=system turns.
func ClaudeTopLevelSystemItemsFor(ctx context.Context, modelName string) bool {
	if ctx != nil {
		if topLevel, ok := ctx.Value(claudeTopLevelSystemItemsContextKey{}).(bool); ok {
			return topLevel
		}
	}
	return util.IsClaudeLegacySystemReminderModel(modelName)
}

// ClaudeMessageAccumulator groups consecutive Claude messages by role.
type ClaudeMessageAccumulator struct {
	messages           [][]byte
	role               string
	content            [][]byte
	toolUseParts       [][]byte
	pendingSystemTurns [][][]byte
	leftoverSystem     [][]byte
	topLevelSystem     bool
}

// NewClaudeMessageAccumulator creates an accumulator sized for the expected messages.
func NewClaudeMessageAccumulator(capacity int) *ClaudeMessageAccumulator {
	return &ClaudeMessageAccumulator{
		messages: NewRawArrayItems(int64(capacity)),
	}
}

// UseTopLevelSystem keeps all system turns outside messages for older models.
func (a *ClaudeMessageAccumulator) UseTopLevelSystem(topLevel bool) {
	a.topLevelSystem = topLevel
}

// Append adds one Claude-shaped message to the current role turn.
func (a *ClaudeMessageAccumulator) Append(message []byte) {
	if len(message) == 0 {
		return
	}
	root := gjson.ParseBytes(message)
	role := root.Get("role").String()
	if role == "system" {
		blocks := claudeMessageContentParts(root.Get("content"))
		if a.topLevelSystem || (a.role == "" && len(a.messages) == 0) {
			a.leftoverSystem = append(a.leftoverSystem, blocks...)
		} else {
			a.QueueSystemTurn(blocks)
		}
		return
	}
	if role != "user" && role != "assistant" {
		return
	}
	parts := claudeMessageContentParts(root.Get("content"))
	if len(parts) == 0 {
		return
	}
	if a.role != "" && a.role != role {
		a.Flush()
	}
	a.role = role
	for _, part := range parts {
		if role == "assistant" && gjson.GetBytes(part, "type").String() == "tool_use" {
			a.toolUseParts = append(a.toolUseParts, part)
			continue
		}
		a.content = append(a.content, part)
	}
}

// Flush closes the current role turn while keeping accumulated messages.
func (a *ClaudeMessageAccumulator) Flush() {
	if a.role == "" {
		return
	}
	parts := a.content
	if len(a.toolUseParts) > 0 {
		combined := make([][]byte, 0, len(a.content)+len(a.toolUseParts))
		combined = append(combined, a.content...)
		combined = append(combined, a.toolUseParts...)
		parts = combined
	}
	if len(parts) > 0 {
		message := []byte(`{"role":"","content":[]}`)
		message, _ = sjson.SetBytes(message, "role", a.role)
		message, _ = sjson.SetRawBytes(message, "content", JoinRawArray(parts))
		a.messages = append(a.messages, message)
		if a.role == "user" && len(a.pendingSystemTurns) > 0 {
			var mergedSystemBlocks [][]byte
			for _, turnBlocks := range a.pendingSystemTurns {
				if len(turnBlocks) == 0 {
					continue
				}
				mergedSystemBlocks = append(mergedSystemBlocks, turnBlocks...)
			}
			if len(mergedSystemBlocks) > 0 {
				systemDoc := []byte(`{"role":"system","content":[]}`)
				systemDoc, _ = sjson.SetRawBytes(systemDoc, "content", JoinRawArray(mergedSystemBlocks))
				a.messages = append(a.messages, systemDoc)
			}
			a.pendingSystemTurns = nil
		}
	}
	a.role = ""
	a.content = nil
	a.toolUseParts = nil
}

// Messages flushes the final turn and returns all accumulated messages.
func (a *ClaudeMessageAccumulator) Messages() [][]byte {
	a.Flush()
	for _, turnBlocks := range a.pendingSystemTurns {
		a.leftoverSystem = append(a.leftoverSystem, turnBlocks...)
	}
	a.pendingSystemTurns = nil
	return a.messages
}

// QueueSystemTurn holds one mid-session system message's blocks until the
// current or next user turn is closed. Anthropic accepts a role=system turn
// only after a user message and before an assistant message or the end of
// messages.
func (a *ClaudeMessageAccumulator) QueueSystemTurn(blocks [][]byte) {
	if len(blocks) == 0 {
		return
	}
	cloned := append([][]byte(nil), blocks...)
	a.pendingSystemTurns = append(a.pendingSystemTurns, cloned)
}

// UnemittedSystemBlocks returns queued system blocks that no user turn
// followed. Callers keep them in the top-level system field.
func (a *ClaudeMessageAccumulator) UnemittedSystemBlocks() [][]byte {
	return a.leftoverSystem
}

// AlignClaudeToolResults orders tool_result blocks by the preceding tool_use IDs,
// preserving non-result content blocks at their existing indexes. If a complete
// one-to-one match is unavailable, the original content is returned.
func AlignClaudeToolResults(content gjson.Result, toolUseIDs []string) gjson.Result {
	if !content.IsArray() || len(toolUseIDs) == 0 {
		return content
	}

	parts := content.Array()
	toolResults := make([]gjson.Result, 0, len(toolUseIDs))
	toolResultIndices := make([]int, 0, len(toolUseIDs))
	for i, part := range parts {
		if part.Get("type").String() == "tool_result" {
			toolResults = append(toolResults, part)
			toolResultIndices = append(toolResultIndices, i)
		}
	}
	if len(toolResults) != len(toolUseIDs) {
		return content
	}

	reorderedResults := make([]gjson.Result, 0, len(toolUseIDs))
	used := make([]bool, len(toolResults))
	for _, toolUseID := range toolUseIDs {
		matched := -1
		for resultIndex, toolResult := range toolResults {
			if !used[resultIndex] && toolUseID != "" && toolResult.Get("tool_use_id").String() == toolUseID {
				matched = resultIndex
				break
			}
		}
		if matched < 0 {
			return content
		}
		used[matched] = true
		reorderedResults = append(reorderedResults, toolResults[matched])
	}

	ordered := make([][]byte, len(parts))
	for i, part := range parts {
		ordered[i] = []byte(part.Raw)
	}
	for i, slotIndex := range toolResultIndices {
		ordered[slotIndex] = []byte(reorderedResults[i].Raw)
	}
	return gjson.ParseBytes(JoinRawArray(ordered))
}

func claudeMessageContentParts(content gjson.Result) [][]byte {
	if !content.Exists() || content.Type == gjson.Null {
		return nil
	}
	if content.Type == gjson.String {
		if content.String() == "" {
			return nil
		}
		part := []byte(`{"type":"text","text":""}`)
		part, _ = sjson.SetBytes(part, "text", content.String())
		return [][]byte{part}
	}
	if !content.IsArray() {
		return nil
	}
	parts := make([][]byte, 0, len(content.Array()))
	content.ForEach(func(_, part gjson.Result) bool {
		if part.IsObject() {
			parts = append(parts, []byte(part.Raw))
		}
		return true
	})
	return parts
}
