package helps

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// QoderToolDeltas combines interleaved function calls without indexing a sparse slice.
type QoderToolDeltas map[int]*qoderFunctionDelta
type qoderFunctionDelta struct {
	id, kind, name string
	args           strings.Builder
}

func (d *QoderToolDeltas) Add(calls gjson.Result) {
	for pos, fragment := range calls.Array() {
		if *d == nil {
			*d = make(QoderToolDeltas)
		}
		idx := pos
		if v := fragment.Get("index"); v.Exists() {
			idx = int(v.Int())
		}
		c := (*d)[idx]
		if c == nil {
			c = &qoderFunctionDelta{kind: "function"}
			(*d)[idx] = c
		}
		if id := fragment.Get("id").String(); id != "" {
			c.id = id
		}
		if kind := fragment.Get("type").String(); kind != "" {
			c.kind = kind
		}
		if name := fragment.Get("function.name").String(); name != "" && c.name != name {
			c.name += name
		}
		c.args.WriteString(fragment.Get("function.arguments").String())
	}
}
func (d QoderToolDeltas) Calls() []map[string]any {
	keys := make([]int, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	calls := make([]map[string]any, 0, len(d))
	for _, k := range keys {
		c := d[k]
		calls = append(calls, map[string]any{"id": c.id, "type": c.kind, "function": map[string]any{"name": c.name, "arguments": c.args.String()}})
	}
	return calls
}

// QoderStreamLeakGuard buffers content once it looks like a tool-protocol echo
// so the stream can be decided as tool_calls vs text at content completion.
type QoderStreamLeakGuard struct {
	allowed map[string]struct{}
	holding bool
	buffer  strings.Builder
}

func NewQoderStreamLeakGuard(allowed map[string]struct{}) *QoderStreamLeakGuard {
	return &QoderStreamLeakGuard{allowed: allowed}
}

// Observe returns (chunkToEmit, buffered). When a chunk opens a possible leak
// candidate, its content delta is stripped and buffered; once the buffered
// text is proven not to be a leak the buffer is released for immediate replay.
// Non-content frames always pass through unchanged.
func (g *QoderStreamLeakGuard) Observe(chunk []byte) ([]byte, bool) {
	if chunk == nil {
		return nil, true
	}
	root := gjson.ParseBytes(chunk)
	content := root.Get("choices.0.delta.content")
	if !content.Exists() || content.Type != gjson.String {
		return chunk, false
	}
	text := content.String()
	if !g.holding {
		if !qoderLooksLikeLeakStart(text) {
			return chunk, false
		}
		g.holding = true
	}
	g.buffer.WriteString(text)
	if !g.candidateStillPlausible() {
		// False alarm: release the buffer as ordinary content.
		held := g.buffer.String()
		g.buffer.Reset()
		g.holding = false
		if held == "" {
			return nil, true
		}
		released, errMarshal := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"content": held},
				"finish_reason": nil,
			}},
		})
		if errMarshal != nil {
			released = chunk
		}
		// Preserve other non-content delta fields from the current chunk so
		// only the content part is replaced by the released text.
		stripped, errSet := sjson.SetBytes(chunk, "choices.0.delta.content", held)
		if errSet == nil {
			return stripped, true
		}
		return released, true
	}
	stripped, errSet := sjson.SetBytes(chunk, "choices.0.delta.content", "")
	if errSet != nil {
		stripped = chunk
	}
	if qoderChunkOnlyCarriesContent(stripped) {
		return nil, true
	}
	return stripped, true
}

// candidateStillPlausible reports whether the buffered text can still become a
// leak block. It checks the marker/DSML prefix shape and a bounded size guard.
func (g *QoderStreamLeakGuard) candidateStillPlausible() bool {
	text := g.buffer.String()
	const maxHold = 32 * 1024
	if len(text) > maxHold {
		return false
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return true
	}
	if strings.Contains(trimmed, "请求调用工具") || strings.Contains(trimmed, "DSML") || strings.Contains(strings.ToLower(trimmed), "<tool_call") {
		return true
	}
	// A marker prefix split across frames: still holding only while the visible
	// text could be the leading part of the marker.
	withoutFence := strings.TrimLeft(trimmed, "`")
	if strings.HasPrefix(strings.ToLower(withoutFence), "json") {
		withoutFence = strings.TrimSpace(withoutFence[4:])
	}
	if withoutFence == "" {
		return true
	}
	return QoderMarkerPrefixOK(withoutFence)
}

func qoderChunkOnlyCarriesContent(chunk []byte) bool {
	root := gjson.ParseBytes(chunk)
	if root.Get("usage").Exists() {
		return false
	}
	delta := root.Get("choices.0.delta")
	if !delta.Exists() || !delta.IsObject() {
		return false
	}
	keys := 0
	delta.ForEach(func(_, _ gjson.Result) bool {
		keys++
		return true
	})
	return keys <= 1
}

func qoderLooksLikeLeakStart(text string) bool {
	if text == "" {
		return false
	}
	if strings.Contains(text, "请求调用工具") || strings.Contains(text, "DSML") || strings.Contains(strings.ToLower(text), "<tool_call") {
		return true
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	return QoderMarkerPrefixOK(trimmed)
}

// Flush decides the held buffer: recovered tool calls, leftover text, or an
// explicit protocol failure.
func (g *QoderStreamLeakGuard) Flush(onCalls func([]map[string]any), onText func(string)) error {
	if !g.holding {
		return nil
	}
	text := g.buffer.String()
	g.buffer.Reset()
	g.holding = false
	if text == "" {
		return nil
	}
	calls, clean, ok := QoderRecoveredToolCalls(text, g.allowed)
	if ok {
		QoderNoteRecovery("leak")
		if strings.TrimSpace(clean) != "" {
			onText(clean)
		}
		onCalls(calls)
		return nil
	}
	trimmed := strings.TrimSpace(QoderOutsideFences(text))
	if QoderLeakResiduePresent(trimmed) || QoderDSMLResiduePresent(trimmed) || QoderLeakGarbageOnly(text) {
		return errors.New(QoderBadArgsErrorDetail)
	}
	onText(text)
	return nil
}
