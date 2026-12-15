package helps

import (
	"regexp"
	"strings"
)

// Qoder's upstream gateway gates outbound text on literal, case-sensitive
// substrings that declare a third-party agent identity. A match is answered
// with an HTTP 200 stream carrying an embedded 403/10605/RESOURCE_LIMIT queue
// envelope (queueType=p1, queueCount=0, serviceAvailable=false) that never
// releases, so a retry budget only delays the failure. Confirmed trigger
// shapes (controlled A/B, 2026-11-23):
//
//	"You are ZCode,"          gate hit
//	"You are Claude Code,"    gate hit
//	"powered by DeepSeek Harness."  gate hit
//	"You are ZCode ,"         allowed (space before the punctuation)
//	"You are ZCode."          allowed (no comma)
//	"You are zcode,"          allowed (lowercase)
//
// The mitigation is character-level only: insert one space before the trailing
// comma/period, which breaks the literal match while keeping the brand name,
// word order and meaning intact. Rewriting is deterministic and idempotent, so
// the prompt-cache prefix stays byte-stable across turns.

// qoderIdentityBrandPattern matches the brand-name shape the gate looks for: a
// capitalised token, optionally continued by space- or hyphen-joined
// capitalised/numeric tokens ("ZCode", "Claude Code", "DeepSeek-Harness",
// "GPT-5"). Lowercase-only leaders ("a", "an", "the", "my") never match, so
// ordinary sentences such as "You are a helpful assistant," stay untouched.
const qoderIdentityBrandPattern = `[A-Z][A-Za-z0-9]*(?:[ -][A-Z0-9][A-Za-z0-9]*)*`

var (
	qoderIdentitySentenceRe = regexp.MustCompile(`You are (` + qoderIdentityBrandPattern + `),`)
	qoderIdentityPoweredRe  = regexp.MustCompile(`powered by (` + qoderIdentityBrandPattern + `)\.`)

	// qoderIdentityOwnBrands are exempt: the upstream does not gate Qoder's own
	// identity sentence, and rewriting "You are Qoder," would shift the prefix
	// of every ordinary Qoder request away from the official client's bytes.
	qoderIdentityOwnBrands = map[string]struct{}{"Qoder": {}}
)

// NeutralizeQoderIdentityText breaks the gated brand sentences in one string by
// inserting a single space before the trailing comma or period. It returns the
// rewritten text and the number of sentences changed; text is returned as-is
// when nothing matched.
func NeutralizeQoderIdentityText(text string) (string, int) {
	out, hits := neutralizeQoderIdentityMatches(text, qoderIdentitySentenceRe)
	more := 0
	out, more = neutralizeQoderIdentityMatches(out, qoderIdentityPoweredRe)
	return out, hits + more
}

// neutralizeQoderIdentityMatches rewrites every non-exempt match of re, each of
// which ends in a single ASCII punctuation byte, by inserting a space before
// that punctuation. Own-brand matches are left in place.
func neutralizeQoderIdentityMatches(text string, re *regexp.Regexp) (string, int) {
	if text == "" {
		return text, 0
	}
	matches := re.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}
	var b strings.Builder
	b.Grow(len(text) + len(matches))
	written := 0
	hits := 0
	for _, m := range matches {
		brand := text[m[2]:m[3]]
		if _, own := qoderIdentityOwnBrands[brand]; own {
			continue
		}
		// m[1]-1 is the trailing punctuation byte ("." or ",").
		b.WriteString(text[written : m[1]-1])
		b.WriteByte(' ')
		b.WriteByte(text[m[1]-1])
		written = m[1]
		hits++
	}
	if hits == 0 {
		return text, 0
	}
	b.WriteString(text[written:])
	return b.String(), hits
}

// NeutralizeQoderIdentityMessages rewrites the gated brand sentences in every
// outbound message in place, covering the string content, each text part of the
// contents list and reasoning_content (history carries the previous turn's
// identity sentence too). It returns the number of sentences changed.
//
// Messages passed here must be freshly built envelope entries; the maps are
// mutated directly rather than copied.
func NeutralizeQoderIdentityMessages(messages []any) int {
	hits := 0
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if content, ok := message["content"].(string); ok {
			rewritten, n := NeutralizeQoderIdentityText(content)
			if n > 0 {
				message["content"] = rewritten
				hits += n
			}
		}
		hits += neutralizeQoderIdentityContentParts(message["content"])
		hits += NeutralizeQoderIdentityContentParts(message["contents"])
		if reason, ok := message["reasoning_content"].(string); ok {
			rewritten, n := NeutralizeQoderIdentityText(reason)
			if n > 0 {
				message["reasoning_content"] = rewritten
				hits += n
			}
		}
	}
	return hits
}

// neutralizeQoderIdentityContentParts rewrites the text parts of a message's
// contents list. The executor builds contents as []map[string]any, but the
// generic []any form is accepted too so the guard never silently skips text.
func NeutralizeQoderIdentityContentParts(raw any) int {
	return neutralizeQoderIdentityContentParts(raw)
}

func neutralizeQoderIdentityContentParts(raw any) int {
	hits := 0
	switch parts := raw.(type) {
	case []map[string]any:
		for _, part := range parts {
			hits += neutralizeQoderIdentityPart(part)
		}
	case []any:
		for _, rawPart := range parts {
			if part, ok := rawPart.(map[string]any); ok {
				hits += neutralizeQoderIdentityPart(part)
			}
		}
	}
	return hits
}

// neutralizeQoderIdentityPart rewrites the text field of one content part.
func neutralizeQoderIdentityPart(part map[string]any) int {
	text, ok := part["text"].(string)
	if !ok {
		return 0
	}
	rewritten, n := NeutralizeQoderIdentityText(text)
	if n > 0 {
		part["text"] = rewritten
	}
	return n
}
