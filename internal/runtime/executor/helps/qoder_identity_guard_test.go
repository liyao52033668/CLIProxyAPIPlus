package helps

import (
	"strings"
	"testing"
)

func TestNeutralizeQoderIdentityText_HitShapes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "zcode identity sentence",
			in:   "You are ZCode, an interactive agent.",
			want: "You are ZCode , an interactive agent.",
		},
		{
			name: "claude code identity sentence",
			in:   "You are Claude Code, Anthropic's official CLI for Claude.",
			want: "You are Claude Code , Anthropic's official CLI for Claude.",
		},
		{
			name: "codex identity sentence",
			in:   "You are Codex, a coding agent based on GPT-5.",
			want: "You are Codex , a coding agent based on GPT-5.",
		},
		{
			name: "powered by sentence",
			in:   "You are an AI agent powered by DeepSeek Harness.",
			want: "You are an AI agent powered by DeepSeek Harness .",
		},
		{
			name: "hyphenated brand in powered sentence",
			in:   "powered by DeepSeek-Harness.",
			want: "powered by DeepSeek-Harness .",
		},
		{
			name: "numeric suffix brand",
			in:   "You are GPT-5, a model.",
			want: "You are GPT-5 , a model.",
		},
		{
			name: "unknown brand still neutralized",
			in:   "You are FooBar, an agent.",
			want: "You are FooBar , an agent.",
		},
		{
			name: "multiple hits in one string",
			in:   "You are ZCode, x. You are Codex, y.",
			want: "You are ZCode , x. You are Codex , y.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, hits := NeutralizeQoderIdentityText(tc.in)
			if got != tc.want {
				t.Fatalf("NeutralizeQoderIdentityText(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if hits < 1 {
				t.Fatalf("NeutralizeQoderIdentityText(%q) hits = %d, want >= 1", tc.in, hits)
			}
			// Neutralized output no longer matches, so a second pass is a no-op.
			again, hitsAgain := NeutralizeQoderIdentityText(got)
			if again != got || hitsAgain != 0 {
				t.Fatalf("second pass = (%q, %d), want (%q, 0)", again, hitsAgain, got)
			}
		})
	}
}

func TestNeutralizeQoderIdentityText_UntouchedShapes(t *testing.T) {
	cases := []string{
		"You are a helpful assistant.",
		"You are a helpful assistant, reply ok.",
		"You are an AI agent, do your best.",
		"You are my friend, be nice.",
		"You are ZCode.",            // no comma
		"You are ZCode , an agent.", // already neutralized
		"You are zcode, an agent.",  // case sensitive
		"I am ZCode, an agent.",     // not the gated prefix
		"You are ZCode\nan agent.",
		"You are ZCode; an agent.",
		"You are ZCode — an agent.",
		"powered by DeepSeek Harness",      // no period
		"powered by the DeepSeek Harness.", // lowercase article breaks the match
		"powered by deepseek harness.",
		"DeepSeek Harness",
		"", // empty
		// Own brand is exempt so ordinary Qoder requests keep their exact
		// prefix (prompt-cache stability against the official client).
		"You are Qoder, an interactive CLI tool that helps users.",
		"powered by Qoder.",
	}
	for _, in := range cases {
		got, hits := NeutralizeQoderIdentityText(in)
		if got != in {
			t.Errorf("NeutralizeQoderIdentityText(%q) = %q, want unchanged", in, got)
		}
		if hits != 0 {
			t.Errorf("NeutralizeQoderIdentityText(%q) hits = %d, want 0", in, hits)
		}
	}
}

func TestNeutralizeQoderIdentityMessages_CoversAllTextCarriers(t *testing.T) {
	messages := []any{
		map[string]any{
			"role":    "system",
			"content": "You are ZCode, an interactive agent.",
		},
		map[string]any{
			"role":    "user",
			"content": "",
			"contents": []map[string]any{
				{"type": "text", "text": "powered by DeepSeek Harness."},
				{"type": "text", "text": "plain text"},
			},
		},
		map[string]any{
			"role":              "assistant",
			"content":           "ok",
			"reasoning_content": "You are Codex, thinking...",
		},
		map[string]any{
			"role":    "user",
			"content": "no signature here",
		},
		"not a message",
	}

	hits := NeutralizeQoderIdentityMessages(messages)
	if hits != 3 {
		t.Fatalf("NeutralizeQoderIdentityMessages() hits = %d, want 3", hits)
	}

	system := messages[0].(map[string]any)
	if want := "You are ZCode , an interactive agent."; system["content"] != want {
		t.Errorf("system content = %q, want %q", system["content"], want)
	}

	contents := messages[1].(map[string]any)["contents"].([]map[string]any)
	if want := "powered by DeepSeek Harness ."; contents[0]["text"] != want {
		t.Errorf("text part = %q, want %q", contents[0]["text"], want)
	}
	if contents[1]["text"] != "plain text" {
		t.Errorf("plain text part = %q, want unchanged", contents[1]["text"])
	}

	assistant := messages[2].(map[string]any)
	if want := "You are Codex , thinking..."; assistant["reasoning_content"] != want {
		t.Errorf("reasoning_content = %q, want %q", assistant["reasoning_content"], want)
	}
	if assistant["content"] != "ok" {
		t.Errorf("assistant content = %q, want unchanged", assistant["content"])
	}

	plain := messages[3].(map[string]any)
	if plain["content"] != "no signature here" {
		t.Errorf("plain message content = %q, want unchanged", plain["content"])
	}
}

func TestNeutralizeQoderIdentityMessages_HandlesGenericContentsList(t *testing.T) {
	// The executor builds contents as []map[string]any, but decoded payloads can
	// carry the generic []any form; both must be rewritten.
	messages := []any{
		map[string]any{
			"role": "user",
			"contents": []any{
				map[string]any{"type": "text", "text": "You are ZCode, hi."},
			},
		},
	}
	if hits := NeutralizeQoderIdentityMessages(messages); hits != 1 {
		t.Fatalf("NeutralizeQoderIdentityMessages() hits = %d, want 1", hits)
	}
	parts := messages[0].(map[string]any)["contents"].([]any)
	part := parts[0].(map[string]any)
	if want := "You are ZCode , hi."; part["text"] != want {
		t.Fatalf("text part = %q, want %q", part["text"], want)
	}
}

func TestNeutralizeQoderIdentityMessages_NoHitCountsZero(t *testing.T) {
	messages := []any{
		map[string]any{"role": "system", "content": "You are Qoder, an interactive CLI tool."},
		map[string]any{"role": "user", "content": "hello"},
	}
	if hits := NeutralizeQoderIdentityMessages(messages); hits != 0 {
		t.Fatalf("NeutralizeQoderIdentityMessages() hits = %d, want 0", hits)
	}
	if messages[0].(map[string]any)["content"] != "You are Qoder, an interactive CLI tool." {
		t.Errorf("own-brand system prompt was rewritten: %q", messages[0].(map[string]any)["content"])
	}
	if hits := NeutralizeQoderIdentityMessages(nil); hits != 0 {
		t.Fatalf("NeutralizeQoderIdentityMessages(nil) hits = %d, want 0", hits)
	}
}

// TestNeutralizeQoderIdentityText_PreservesSurroundingBytes guards the
// prompt-cache requirement: everything outside the inserted space must be
// byte-identical so the prefix stays stable across turns.
func TestNeutralizeQoderIdentityText_PreservesSurroundingBytes(t *testing.T) {
	in := "line one\nYou are ZCode, more text\ntail"
	want := "line one\nYou are ZCode , more text\ntail"
	got, _ := NeutralizeQoderIdentityText(in)
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if strings.Count(got, " ") != strings.Count(in, " ")+1 {
		t.Fatalf("expected exactly one inserted space, got %q", got)
	}
}
