package helps

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

const (
	qwenworkThinkOpen  = "<think>"
	qwenworkThinkClose = "</think>"
)

// QwenworkThoughtPiece is one classified slice of streamed model output.
type QwenworkThoughtPiece struct {
	Text      string
	Reasoning string
}

// QwenworkThoughtSplitter separates leading <think>...</think> reasoning
// blocks from regular content. It decides immediately once leading
// non-whitespace cannot prefix <think>, tolerates tags split across stream
// chunks, and passes unmatched </think> through as literal text.
type QwenworkThoughtSplitter struct {
	pending string
	inThink bool
	decided bool
}

// Feed ingests the next chunk of streamed content and returns any pieces ready
// to emit immediately.
func (s *QwenworkThoughtSplitter) Feed(input string) []QwenworkThoughtPiece {
	if input == "" {
		return nil
	}
	s.pending += input
	var out []QwenworkThoughtPiece
	for {
		if s.inThink {
			end := strings.Index(s.pending, qwenworkThinkClose)
			if end < 0 {
				keep := qwenworkPartialTagSuffix(s.pending, qwenworkThinkClose)
				if keep < len(s.pending) {
					out = append(out, QwenworkThoughtPiece{Reasoning: s.pending[:len(s.pending)-keep]})
				}
				s.pending = s.pending[len(s.pending)-keep:]
				return out
			}
			if end > 0 {
				out = append(out, QwenworkThoughtPiece{Reasoning: s.pending[:end]})
			}
			s.pending = s.pending[end+len(qwenworkThinkClose):]
			s.inThink = false
			s.decided = true
			if s.pending == "" {
				return out
			}
			continue
		}
		if !s.decided {
			trimmed := strings.TrimLeft(s.pending, " \t\r\n")
			if trimmed == "" {
				out = append(out, QwenworkThoughtPiece{Text: s.pending})
				s.pending = ""
				return out
			}
			leadingLen := len(s.pending) - len(trimmed)
			if strings.HasPrefix(trimmed, qwenworkThinkOpen) {
				if leadingLen > 0 {
					out = append(out, QwenworkThoughtPiece{Text: s.pending[:leadingLen]})
				}
				s.pending = trimmed[len(qwenworkThinkOpen):]
				s.inThink = true
				continue
			}
			if qwenworkIsTagPrefix(trimmed, qwenworkThinkOpen) {
				if leadingLen > 0 {
					out = append(out, QwenworkThoughtPiece{Text: s.pending[:leadingLen]})
					s.pending = trimmed
				}
				return out
			}
			// Leading non-whitespace cannot prefix <think>; emit immediately.
			s.decided = true
			continue
		}

		if s.pending != "" {
			out = append(out, QwenworkThoughtPiece{Text: s.pending})
			s.pending = ""
		}
		return out
	}
}

// Flush emits any remaining buffered bytes at the end of a stream.
func (s *QwenworkThoughtSplitter) Flush() []QwenworkThoughtPiece {
	if s.pending == "" {
		s.inThink = false
		s.decided = true
		return nil
	}
	piece := QwenworkThoughtPiece{Text: s.pending}
	if s.inThink {
		piece = QwenworkThoughtPiece{Reasoning: s.pending}
	}
	s.pending = ""
	s.inThink = false
	s.decided = true
	return []QwenworkThoughtPiece{piece}
}

func qwenworkIsTagPrefix(text string, tags ...string) bool {
	for _, tag := range tags {
		if len(text) < len(tag) && strings.HasPrefix(tag, text) {
			return true
		}
	}
	return false
}

func qwenworkPartialTagSuffix(text string, tags ...string) int {
	keep := 0
	for _, tag := range tags {
		limit := len(tag) - 1
		if len(text) < limit {
			limit = len(text)
		}
		for size := limit; size > keep; size-- {
			if strings.HasSuffix(text, tag[:size]) {
				keep = size
				break
			}
		}
	}
	return keep
}

// QwenworkJoinThoughtPieces concatenates text and reasoning segments from pieces.
func QwenworkJoinThoughtPieces(pieces []QwenworkThoughtPiece) (string, string) {
	var text strings.Builder
	var reasoning strings.Builder
	for _, piece := range pieces {
		text.WriteString(piece.Text)
		reasoning.WriteString(piece.Reasoning)
	}
	return text.String(), reasoning.String()
}

// QwenworkThoughtFilter maintains per-choice splitters across an SSE stream.
type QwenworkThoughtFilter struct {
	choices map[int]*QwenworkThoughtSplitter
	id      string
	object  string
	created any
}

// NewQwenworkThoughtFilter creates a new streaming thought filter.
func NewQwenworkThoughtFilter() *QwenworkThoughtFilter {
	return &QwenworkThoughtFilter{choices: map[int]*QwenworkThoughtSplitter{}}
}

func (f *QwenworkThoughtFilter) splitter(index int) *QwenworkThoughtSplitter {
	splitter := f.choices[index]
	if splitter == nil {
		splitter = &QwenworkThoughtSplitter{}
		f.choices[index] = splitter
	}
	return splitter
}

func (f *QwenworkThoughtFilter) rememberMetadata(doc map[string]any) {
	if value, ok := doc["id"].(string); ok && value != "" {
		f.id = value
	}
	if value, ok := doc["object"].(string); ok && value != "" {
		f.object = value
	}
	if value, ok := doc["created"]; ok {
		f.created = value
	}
}

func qwenworkMergeReasoning(existing any, extracted string) string {
	current, _ := existing.(string)
	return current + extracted
}

func qwenworkMergeThoughtDelta(delta map[string]any, text, reasoning string) bool {
	changed := false
	if text != "" {
		current, _ := delta["content"].(string)
		delta["content"] = current + text
		changed = true
	}
	if reasoning != "" {
		delta["reasoning_content"] = qwenworkMergeReasoning(delta["reasoning_content"], reasoning)
		changed = true
	}
	return changed
}

func isNoopThoughtSSEChunk(doc map[string]any) bool {
	if usage, exists := doc["usage"]; exists && usage != nil {
		return false
	}
	choices, _ := doc["choices"].([]any)
	if len(choices) == 0 {
		return false
	}
	for _, rawChoice := range choices {
		choice, ok := rawChoice.(map[string]any)
		if !ok {
			return false
		}
		if finish, _ := choice["finish_reason"].(string); finish != "" {
			return false
		}
		delta, _ := choice["delta"].(map[string]any)
		if len(delta) > 0 {
			return false
		}
	}
	return true
}

// QwenworkFilterCompletionThoughts extracts leading <think>...</think> blocks
// from a non-streaming OpenAI chat completion payload into reasoning_content.
func QwenworkFilterCompletionThoughts(payload []byte) ([]byte, error) {
	var doc map[string]any
	if json.Unmarshal(payload, &doc) != nil || doc == nil {
		return payload, nil
	}
	choices, _ := doc["choices"].([]any)
	changed := false
	for _, rawChoice := range choices {
		choice, _ := rawChoice.(map[string]any)
		message, _ := choice["message"].(map[string]any)
		content, _ := message["content"].(string)
		if content == "" {
			continue
		}
		var splitter QwenworkThoughtSplitter
		pieces := append(splitter.Feed(content), splitter.Flush()...)
		text, reasoning := QwenworkJoinThoughtPieces(pieces)
		if text != content {
			message["content"] = text
			changed = true
		}
		if reasoning != "" {
			message["reasoning_content"] = qwenworkMergeReasoning(message["reasoning_content"], reasoning)
			changed = true
		}
	}
	if !changed {
		return payload, nil
	}
	return json.Marshal(doc)
}

// FilterSSELine extracts leading <think>...</think> blocks from one SSE line.
// No-op empty-content chunks produced while buffering a partial tag are omitted.
func (f *QwenworkThoughtFilter) FilterSSELine(line []byte) ([][]byte, error) {
	trimmed := bytes.TrimSpace(line)
	payload, ok := bytes.CutPrefix(trimmed, []byte("data:"))
	if !ok {
		return [][]byte{line}, nil
	}
	jsonPart := bytes.TrimSpace(payload)
	if bytes.Equal(jsonPart, []byte("[DONE]")) {
		var out [][]byte
		if chunk := f.FlushSSEChunk(); len(chunk) > 0 {
			out = append(out, chunk)
		}
		return append(out, line), nil
	}
	if len(jsonPart) == 0 || jsonPart[0] != '{' {
		return [][]byte{line}, nil
	}
	var doc map[string]any
	if json.Unmarshal(jsonPart, &doc) != nil || doc == nil {
		return [][]byte{line}, nil
	}
	f.rememberMetadata(doc)
	choices, _ := doc["choices"].([]any)
	changed := false
	for _, rawChoice := range choices {
		choice, _ := rawChoice.(map[string]any)
		index := 0
		if value, ok := choice["index"].(float64); ok {
			index = int(value)
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			delta = map[string]any{}
			choice["delta"] = delta
		}
		splitter := f.splitter(index)
		if content, ok := delta["content"].(string); ok && content != "" {
			text, reasoning := QwenworkJoinThoughtPieces(splitter.Feed(content))
			if text != content || reasoning != "" {
				if text == "" {
					delete(delta, "content")
				} else {
					delta["content"] = text
				}
				if reasoning != "" {
					delta["reasoning_content"] = qwenworkMergeReasoning(delta["reasoning_content"], reasoning)
				}
				changed = true
			}
		}
		if finish, _ := choice["finish_reason"].(string); finish != "" {
			text, reasoning := QwenworkJoinThoughtPieces(splitter.Flush())
			if qwenworkMergeThoughtDelta(delta, text, reasoning) {
				changed = true
			}
		}
	}
	if !changed {
		return [][]byte{line}, nil
	}
	if isNoopThoughtSSEChunk(doc) {
		return nil, nil
	}
	updated, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	ending := []byte{}
	if bytes.HasSuffix(line, []byte("\r\n")) {
		ending = []byte("\r\n")
	} else if bytes.HasSuffix(line, []byte("\n")) {
		ending = []byte("\n")
	}
	filtered := append(append([]byte("data: "), updated...), ending...)
	return [][]byte{filtered}, nil
}

// FlushSSEChunk emits any buffered partial tag content at stream termination.
func (f *QwenworkThoughtFilter) FlushSSEChunk() []byte {
	indices := make([]int, 0, len(f.choices))
	for index := range f.choices {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	var choices []any
	for _, index := range indices {
		text, reasoning := QwenworkJoinThoughtPieces(f.choices[index].Flush())
		if text == "" && reasoning == "" {
			continue
		}
		delta := map[string]any{}
		qwenworkMergeThoughtDelta(delta, text, reasoning)
		choices = append(choices, map[string]any{"index": index, "delta": delta})
	}
	if len(choices) == 0 {
		return nil
	}
	doc := map[string]any{"choices": choices}
	if f.id != "" {
		doc["id"] = f.id
	}
	if f.object != "" {
		doc["object"] = f.object
	}
	if f.created != nil {
		doc["created"] = f.created
	}
	raw, _ := json.Marshal(doc)
	return append([]byte("data: "), append(raw, []byte("\n\n")...)...)
}
