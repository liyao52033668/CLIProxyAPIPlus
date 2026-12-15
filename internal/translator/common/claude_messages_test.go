package common

import (
	"context"
	"testing"

	"github.com/tidwall/gjson"
)

func TestClaudeTopLevelSystemItemsContextAndFallback(t *testing.T) {
	// Without context override, falls back to legacy model detection (including suffixes).
	if !ClaudeTopLevelSystemItemsFor(context.Background(), "claude-opus-4-6(high)") {
		t.Fatal("expected claude-opus-4-6(high) to require top-level system items")
	}
	if ClaudeTopLevelSystemItemsFor(context.Background(), "claude-opus-4-8") {
		t.Fatal("expected future model to allow mid-conversation system turns")
	}

	// Explicit context overrides model check in both directions.
	ctxFalse := WithClaudeTopLevelSystemItems(nil, false)
	if ClaudeTopLevelSystemItemsFor(ctxFalse, "claude-opus-4-6") {
		t.Fatal("expected ctx override=false to take precedence")
	}
	ctxTrue := WithClaudeTopLevelSystemItems(context.Background(), true)
	if !ClaudeTopLevelSystemItemsFor(ctxTrue, "claude-opus-4-8") {
		t.Fatal("expected ctx override=true to take precedence")
	}
}

func TestClaudeMessageAccumulator_MergesConsecutiveQueuedSystemTurns(t *testing.T) {
	acc := NewClaudeMessageAccumulator(4)
	acc.Append([]byte(`{"role":"user","content":"hello"}`))
	acc.QueueSystemTurn([][]byte{[]byte(`{"type":"text","text":"sys 1"}`)})
	acc.QueueSystemTurn([][]byte{[]byte(`{"type":"text","text":"sys 2"}`), []byte(`{"type":"text","text":"sys 3"}`)})
	acc.Append([]byte(`{"role":"assistant","content":"hi there"}`))

	msgs := acc.Messages()
	if len(msgs) != 3 {
		t.Fatalf("len(msgs) = %d, want 3 (user, single merged system, assistant); msgs=%q", len(msgs), msgs)
	}
	if got := gjson.GetBytes(msgs[0], "role").String(); got != "user" {
		t.Fatalf("msgs[0].role = %q, want user", got)
	}
	if got := gjson.GetBytes(msgs[1], "role").String(); got != "system" {
		t.Fatalf("msgs[1].role = %q, want system", got)
	}
	sysBlocks := gjson.GetBytes(msgs[1], "content").Array()
	if len(sysBlocks) != 3 {
		t.Fatalf("merged system content blocks = %d, want 3: %s", len(sysBlocks), string(msgs[1]))
	}
	wantTexts := []string{"sys 1", "sys 2", "sys 3"}
	for i, want := range wantTexts {
		if got := sysBlocks[i].Get("text").String(); got != want {
			t.Fatalf("system block[%d] = %q, want %q", i, got, want)
		}
	}
	if got := gjson.GetBytes(msgs[2], "role").String(); got != "assistant" {
		t.Fatalf("msgs[2].role = %q, want assistant", got)
	}
	if len(acc.UnemittedSystemBlocks()) != 0 {
		t.Fatalf("expected 0 unemitted system blocks, got %d", len(acc.UnemittedSystemBlocks()))
	}
}

func TestClaudeMessageAccumulator_UnemittedSystemBlocksWithoutUserTurn(t *testing.T) {
	acc := NewClaudeMessageAccumulator(2)
	acc.Append([]byte(`{"role":"assistant","content":"initial"}`))
	acc.QueueSystemTurn([][]byte{[]byte(`{"type":"text","text":"orphan 1"}`)})
	acc.QueueSystemTurn([][]byte{[]byte(`{"type":"text","text":"orphan 2"}`)})

	msgs := acc.Messages()
	if len(msgs) != 1 || gjson.GetBytes(msgs[0], "role").String() != "assistant" {
		t.Fatalf("unexpected messages: %q", msgs)
	}
	unemitted := acc.UnemittedSystemBlocks()
	if len(unemitted) != 2 {
		t.Fatalf("len(unemitted) = %d, want 2", len(unemitted))
	}
	if gjson.GetBytes(unemitted[0], "text").String() != "orphan 1" || gjson.GetBytes(unemitted[1], "text").String() != "orphan 2" {
		t.Fatalf("unexpected unemitted blocks: %q", unemitted)
	}
}
