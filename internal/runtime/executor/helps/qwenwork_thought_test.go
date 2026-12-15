package helps

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestQwenworkThoughtSplitter(t *testing.T) {
	cases := []struct {
		name      string
		chunks    []string
		wantText  string
		wantThink string
	}{
		{name: "complete block", chunks: []string{"<think>hidden</think>before after"}, wantText: "before after", wantThink: "hidden"},
		{name: "split tags", chunks: []string{"<thi", "nk>hidden</thi", "nk>before after"}, wantText: "before after", wantThink: "hidden"},
		{name: "unclosed block", chunks: []string{"<think>hidden"}, wantThink: "hidden"},
		{name: "partial opener", chunks: []string{"before <thi"}, wantText: "before <thi"},
		{name: "stray close passes through", chunks: []string{"line</think>garbage"}, wantText: "line</think>garbage"},
		{name: "leading close passes through", chunks: []string{"</think>literal"}, wantText: "</think>literal"},
		{name: "many stray closes pass through", chunks: []string{strings.Repeat("note </think> ", 12)}, wantText: strings.Repeat("note </think> ", 12)},
		{name: "literal tags in code", chunks: []string{`const thinkOpen = "<think>"; const thinkClose = "</think>";`}, wantText: `const thinkOpen = "<think>"; const thinkClose = "</think>";`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var splitter QwenworkThoughtSplitter
			var pieces []QwenworkThoughtPiece
			for _, chunk := range tc.chunks {
				pieces = append(pieces, splitter.Feed(chunk)...)
			}
			pieces = append(pieces, splitter.Flush()...)
			text, reasoning := QwenworkJoinThoughtPieces(pieces)
			if text != tc.wantText || reasoning != tc.wantThink {
				t.Fatalf("text=%q reasoning=%q, want text=%q reasoning=%q", text, reasoning, tc.wantText, tc.wantThink)
			}
		})
	}
}

func TestQwenworkThoughtSplitterImmediateTTFT(t *testing.T) {
	var splitter QwenworkThoughtSplitter
	pieces := splitter.Feed("H")
	text, reasoning := QwenworkJoinThoughtPieces(pieces)
	if text != "H" || reasoning != "" {
		t.Fatalf("expected immediate first-byte text emission, got text=%q reasoning=%q", text, reasoning)
	}
}

func TestQwenworkThoughtFilterSSESkipsNoopBufferedChunks(t *testing.T) {
	filter := NewQwenworkThoughtFilter()

	// Partial <think> prefix should buffer without emitting an empty-content SSE chunk.
	lines, err := filter.FilterSSELine([]byte(`data: {"model":"flash","choices":[{"index":0,"delta":{"content":"<thi"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Fatalf("expected partial tag chunk to be suppressed, got %d lines: %q", len(lines), lines)
	}

	// Completing <think> with no reasoning body yet should also suppress empty chunk.
	lines, err = filter.FilterSSELine([]byte(`data: {"model":"flash","choices":[{"index":0,"delta":{"content":"nk>"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Fatalf("expected empty opener completion chunk to be suppressed, got %d lines: %q", len(lines), lines)
	}

	// Reasoning + close + answer emits reasoning_content and content cleanly.
	lines, err = filter.FilterSSELine([]byte(`data: {"model":"flash","choices":[{"index":0,"delta":{"content":"hidden</think>answer"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(lines))
	}
	got := strings.TrimPrefix(strings.TrimSpace(string(lines[0])), "data: ")
	var doc struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatalf("decode filtered line: %v", err)
	}
	if len(doc.Choices) != 1 || doc.Choices[0].Delta.Content != "answer" || doc.Choices[0].Delta.ReasoningContent != "hidden" {
		t.Fatalf("unexpected filtered delta: %+v", doc)
	}
}

func TestQwenworkThoughtFilterSSEUnmatchedClosePassesThrough(t *testing.T) {
	filter := NewQwenworkThoughtFilter()
	line := []byte(`data: {"model":"flash","choices":[{"index":0,"delta":{"content":"line</think>garbage"}}]}`)
	lines, err := filter.FilterSSELine(line)
	if err != nil {
		t.Fatalf("expected unmatched close tag to pass through without error, got %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(lines))
	}
	got := strings.TrimPrefix(strings.TrimSpace(string(lines[0])), "data: ")
	if content := gjson.Get(got, "choices.0.delta.content").String(); content != "line</think>garbage" {
		t.Fatalf("content = %q, want line</think>garbage", content)
	}
}

func TestQwenworkFilterCompletionThoughts(t *testing.T) {
	payload := []byte(`{"model":"qwenwork/flash","choices":[{"message":{"content":"<think>reason</think>answer"}}]}`)
	out, err := QwenworkFilterCompletionThoughts(payload)
	if err != nil {
		t.Fatalf("QwenworkFilterCompletionThoughts: %v", err)
	}
	if got := gjson.GetBytes(out, "choices.0.message.content").String(); got != "answer" {
		t.Fatalf("content = %q, want answer", got)
	}
	if got := gjson.GetBytes(out, "choices.0.message.reasoning_content").String(); got != "reason" {
		t.Fatalf("reasoning_content = %q, want reason", got)
	}
}
