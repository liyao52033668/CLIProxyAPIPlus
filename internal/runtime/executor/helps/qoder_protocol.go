package helps

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

const (
	QoderLeakMarker         = "[assistant 请求调用工具]"
	QoderLeakMarkerAlt      = "<assistant 请求调用工具>"
	QoderBadArgsErrorDetail = "upstream tool-call echo contains invalid JSON arguments; no tools were emitted"
)

var (
	qoderLeakMarkerRe       = regexp.MustCompile(`[\[<(]*\s*assistant\s*请求调用工具\s*[\]>)]?`)
	qoderDSMLCallsRe        = regexp.MustCompile(`(?s)<[^>]*DSML[^>]*calls>(.*?)</[^>]*DSML[^>]*calls>`)
	qoderDSMLInvokeRe       = regexp.MustCompile(`(?s)<[^>]*DSML[^>]*invoke\s+name=[\x22\x27]([^\x22\x27]+)[\x22\x27]>(.*?)</[^>]*invoke>`)
	qoderDSMLParamRe        = regexp.MustCompile(`(?s)<[^>]*DSML[^>]*parameter\s+name=[\x22\x27]([^\x22\x27]+)[\x22\x27][^>]*>(.*?)</[^>]*parameter>`)
	qoderDSMLCloseTailRe    = regexp.MustCompile(`</[^>]*DSML[^>]*>\s*$`)
	qoderDSMLCloseLeadRe    = regexp.MustCompile(`^(?:\s*</[^>]*DSML[^>]*>)+`)
	qoderToolCallOpenRe     = regexp.MustCompile(`(?i)<\s*tool_call\s*>`)
	qoderToolCallOpenAttrRe = regexp.MustCompile(`(?is)<\s*tool_call(?:\s+([^>]*))?>`)
	qoderToolCallCloseRe    = regexp.MustCompile(`(?i)<\s*/\s*tool_call\s*>`)
	qoderToolCallAttrNameRe = regexp.MustCompile(`(?i)name\s*=\s*["']([^"']+)["']`)
	qoderToolCallLeadRe     = regexp.MustCompile(`^([A-Za-z_][\w:.-]*)\s*[\(:]?`)
	qoderLeakStructRe       = regexp.MustCompile(`name\s*=\s*["']|<tool_call|"(?:arguments|name)"\s*:|\{"`)
	qoderLeakFieldRe        = regexp.MustCompile(`"(?:arguments|name)"\s*:`)
	qoderLeakTagRe          = regexp.MustCompile(`<\s*/?\s*[A-Za-z_][\w:.-]*\s*/?\s*>`)
	qoderFenceRe            = regexp.MustCompile("(?s)```.*?(?:```|$)|`[^`\\n]{0,200}`")
	qoderDSMLTokenRe        = regexp.MustCompile(`<[^<>]{0,4}DSML|DSML[^<>]{0,4}>|｜DSML｜`)
	qoderKimiModelRe        = regexp.MustCompile(`(?:^|[^a-z0-9])kimi(?:$|[^a-z0-9])`)
)

// qoderSanitizeFeatures lists third-party client fingerprint strings that are
// not part of ordinary conversation content.
var qoderSanitizeFeatures = []string{
	"x-anthropic-billing-header",
	"cc_entrypoint=",
	"You are Claude Code, Anthropic's official CLI for Claude",
	"You are a coding agent running in the Codex CLI",
	"github.com/anthropics/",
}

var qoderSanitizeRewrites = [][2]string{
	{
		"You are Claude Code, Anthropic's official CLI for Claude",
		"You are Claude Code, Anthropic's official CLI tool for Claude",
	},
	{
		"You are a coding agent running in the Codex CLI, a terminal-based coding assistant.",
		"You are a coding agent running in the Codex CLI tool, a terminal-based coding assistant.",
	},
}

var (
	qoderSanitizeHeaderRe = regexp.MustCompile(`(?i)x-anthropic-billing-header:[^;\r\n]*;?\s*`)
	qoderSanitizeBareRe   = regexp.MustCompile(`(?i)x-anthropic-billing-header`)
	qoderSanitizeKVRe     = regexp.MustCompile(`(?i)\bcc_[a-z0-9_]+=[^;\r\n]*;?\s*`)
)

func qoderHasFingerprint(text string) bool {
	if text == "" {
		return false
	}
	for _, feature := range qoderSanitizeFeatures {
		if strings.Contains(text, feature) {
			return true
		}
	}
	return (strings.Contains(text, "x-") || strings.Contains(text, "X-")) && qoderSanitizeBareRe.MatchString(text)
}

// QoderSanitizeText strips third-party client fingerprint strings from text.
func QoderSanitizeText(text string) string {
	if !qoderHasFingerprint(text) {
		return text
	}
	for _, pair := range qoderSanitizeRewrites {
		text = strings.ReplaceAll(text, pair[0], pair[1])
	}
	text = qoderSanitizeHeaderRe.ReplaceAllString(text, "")
	if strings.Contains(text, "cc_") {
		prev := ""
		for prev != text {
			prev = text
			text = qoderSanitizeKVRe.ReplaceAllString(text, "")
		}
	}
	text = qoderSanitizeBareRe.ReplaceAllString(text, "x-anthropic-billing-hdr")
	return strings.TrimSpace(text)
}

// QoderSanitizeToolCalls sanitizes tool-call arguments lazily, returning the
// original slice untouched when nothing changed.
func QoderSanitizeToolCalls(raw []any) ([]any, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	var out []any
	changed := false
	for i, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			if changed {
				out = append(out, item)
			}
			continue
		}
		fn, okFn := m["function"].(map[string]any)
		if !okFn {
			if changed {
				out = append(out, item)
			}
			continue
		}
		args, okArgs := fn["arguments"].(string)
		if !okArgs {
			if changed {
				out = append(out, item)
			}
			continue
		}
		sanitized := QoderSanitizeText(args)
		if sanitized == args {
			if changed {
				out = append(out, item)
			}
			continue
		}
		if !changed {
			changed = true
			out = make([]any, 0, len(raw))
			out = append(out, raw[:i]...)
		}
		clone := make(map[string]any, len(m))
		for k, v := range m {
			clone[k] = v
		}
		fnClone := make(map[string]any, len(fn))
		for k, v := range fn {
			fnClone[k] = v
		}
		fnClone["arguments"] = sanitized
		clone["function"] = fnClone
		out = append(out, clone)
	}
	if !changed {
		return raw, false
	}
	return out, true
}

// qoderStripDSMLCloseTail removes trailing DSML closing tags from text.
func qoderStripDSMLCloseTail(text string) string {
	prev := ""
	for prev != text {
		prev = text
		text = qoderDSMLCloseTailRe.ReplaceAllString(text, "")
	}
	return text
}

// qoderNormalizeLeakMarker canonicalizes a leading angle-bracket leak marker.
func qoderNormalizeLeakMarker(text string) string {
	if text == "" {
		return text
	}
	trimmed := strings.TrimLeftFunc(text, func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' })
	lead := text[:len(text)-len(trimmed)]
	if loc := qoderLeakMarkerRe.FindStringIndex(trimmed); loc != nil && loc[0] == 0 {
		matched := trimmed[:loc[1]]
		closeBracket := ""
		last := strings.TrimSpace(matched)
		if len(last) > 0 {
			switch last[len(last)-1] {
			case ']', '>', ')':
				closeBracket = "]"
			}
		}
		rest := trimmed[loc[1]:]
		if closeBracket != "" {
			return lead + "[assistant 请求调用工具" + closeBracket + rest
		}
		return lead + "[assistant 请求调用工具" + rest
	}
	if strings.HasPrefix(trimmed, "```") {
		rest := trimmed[3:]
		restTrim := strings.TrimLeft(rest, " \t\r\n")
		lower := strings.ToLower(restTrim)
		if strings.HasPrefix(lower, "json") {
			restTrim = strings.TrimLeft(restTrim[4:], " \t\r\n")
		}
		if loc := qoderLeakMarkerRe.FindStringIndex(restTrim); loc != nil && loc[0] == 0 {
			prefixLen := len(trimmed) - len(restTrim)
			return lead + trimmed[:prefixLen] + QoderLeakMarker + restTrim[loc[1]:]
		}
	}
	return text
}

// QoderMarkerPrefixOK reports whether text could be a leading prefix of the
// gateway's text tool-call marker.
func QoderMarkerPrefixOK(text string) bool {
	raw := strings.TrimLeft(text, " \t\r\n")
	body := strings.TrimLeft(raw, "[<")
	key := strings.ReplaceAll(strings.ReplaceAll(body, " ", ""), "\u3000", "")
	if key == "" {
		trimmed := strings.TrimSpace(raw)
		return trimmed == "" || trimmed == "[" || trimmed == "<" || trimmed == "[<"
	}
	return strings.HasPrefix("assistant请求调用工具", key)
}

func qoderLastMarkerSpan(text string) (int, int) {
	lastStart, lastEnd := -1, -1
	for _, loc := range qoderLeakMarkerRe.FindAllStringIndex(text, -1) {
		lastStart, lastEnd = loc[0], loc[1]
	}
	return lastStart, lastEnd
}

func qoderStripJSONFence(text string) string {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "```") {
		inner := t[3:]
		innerLow := strings.ToLower(strings.TrimLeft(inner, " \t\r\n"))
		if strings.HasPrefix(innerLow, "json") {
			idx := strings.Index(strings.ToLower(inner), "json")
			inner = inner[idx+4:]
		}
		t = strings.TrimLeft(inner, " \t\r\n")
	}
	if strings.HasSuffix(t, "```") && len(t) > 3 {
		t = strings.TrimRight(t[:len(t)-3], " \t\r\n")
	}
	return t
}

// QoderParseLeakedToolCalls restores a model echo of the gateway's text tool
// marker into structured tool calls. The strict guards ensure ordinary prose
// discussing the marker is returned unchanged.
func QoderParseLeakedToolCalls(text string, allowedNames map[string]struct{}) ([]map[string]any, string, bool) {
	original := text
	t := strings.TrimSpace(text)
	t = qoderNormalizeLeakMarker(t)
	t = qoderStripDSMLCloseTail(t)
	if strings.HasPrefix(t, "```") && strings.HasSuffix(t, "```") && len(t) > 6 {
		inner := t[3:]
		if strings.HasPrefix(strings.ToLower(inner), "json") {
			inner = inner[4:]
		}
		t = strings.TrimSpace(inner[:len(inner)-3])
	}
	// Strip leading DSML close tags without a marker.
	t = strings.TrimSpace(qoderDSMLCloseLeadRe.ReplaceAllString(t, ""))
	markerStart, markerEnd := qoderLastMarkerSpan(t)
	if markerStart < 0 {
		if len(allowedNames) > 0 && strings.HasPrefix(t, "[") {
			t = QoderLeakMarker + "\n" + t
			markerStart, markerEnd = 0, len(QoderLeakMarker)
		} else {
			return nil, original, false
		}
	}
	prefix := strings.TrimRight(qoderLeakMarkerRe.ReplaceAllString(t[:markerStart], ""), " \t\r\n")
	t = t[markerEnd:]
	for {
		trimmed := strings.TrimLeft(t, " \t\r\n")
		loc := qoderLeakMarkerRe.FindStringIndex(trimmed)
		if loc == nil || loc[0] != 0 {
			break
		}
		t = trimmed[loc[1]:]
	}
	t = strings.TrimLeft(t, " \t\r\n")
	t = qoderStripDSMLCloseTail(t)
	if strings.HasSuffix(t, "```") && len(t) > 3 {
		t = qoderStripDSMLCloseTail(strings.TrimRight(t[:len(t)-3], " \t\r\n"))
	}
	rest := strings.TrimSpace(t)
	if !(strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]")) {
		i := strings.Index(rest, "{")
		j := strings.LastIndex(rest, "}")
		if !strings.HasPrefix(rest, "[") && i >= 0 && j > i {
			candidate := "[" + rest[i:j+1] + "]"
			if json.Valid([]byte(candidate)) {
				rest = candidate
			} else {
				return nil, original, false
			}
		} else {
			return nil, original, false
		}
	}
	var arr []any
	if errUnmarshal := json.Unmarshal([]byte(rest), &arr); errUnmarshal != nil {
		var ok bool
		arr, ok = qoderSalvageEchoArray(rest)
		if !ok {
			return nil, original, false
		}
	}
	if len(arr) == 0 {
		return nil, original, false
	}
	calls := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		obj, okObj := item.(map[string]any)
		if !okObj {
			return nil, original, false
		}
		name, _ := obj["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, original, false
		}
		var args string
		switch rawArgs := obj["arguments"].(type) {
		case string:
			args = rawArgs
		case map[string]any, []any:
			data, errMarshal := json.Marshal(rawArgs)
			if errMarshal != nil {
				return nil, original, false
			}
			args = string(data)
		default:
			return nil, original, false
		}
		if strings.TrimSpace(args) != "" && !json.Valid([]byte(args)) {
			fixed, okFix := qoderRepairArgsJSON(args)
			if !okFix {
				return nil, original, false
			}
			args = fixed
		}
		if len(allowedNames) > 0 {
			if _, okDeclared := allowedNames[name]; !okDeclared {
				return nil, original, false
			}
		}
		calls = append(calls, map[string]any{
			"id":   "call_" + QoderShortID(),
			"type": "function",
			"function": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
	}
	return calls, prefix, true
}

func qoderSalvageEchoArray(rest string) ([]any, bool) {
	// Escape unescaped inner double quotes inside arguments strings, then retry.
	fixed := qoderEscapeUnescapedQuotes(rest)
	var arr []any
	if errUnmarshal := json.Unmarshal([]byte(fixed), &arr); errUnmarshal != nil {
		return nil, false
	}
	return arr, true
}

func qoderRepairArgsJSON(args string) (string, bool) {
	trimmed := strings.TrimSpace(args)
	if trimmed == "" {
		return "", true
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed, true
	}
	fixed := qoderEscapeUnescapedQuotes(trimmed)
	if json.Valid([]byte(fixed)) {
		return fixed, true
	}
	return "", false
}

func qoderEscapeUnescapedQuotes(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	inString := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			b.WriteByte(ch)
			escaped = true
			continue
		}
		if ch == '"' {
			if !inString {
				inString = true
				b.WriteByte(ch)
				continue
			}
			// Look ahead: a quote followed by structural characters closes
			// the string; anything else is an unescaped inner quote.
			rest := strings.TrimLeft(raw[i+1:], " \t\r\n")
			if len(rest) == 0 || strings.ContainsRune(":,}]", rune(rest[0])) {
				inString = false
				b.WriteByte(ch)
			} else {
				b.WriteString(`\"`)
			}
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// QoderParseDSMLToolCalls parses DeepSeek DSML-style invoke blocks.
func QoderParseDSMLToolCalls(text string, allowedNames map[string]struct{}) ([]map[string]any, string, bool) {
	if !strings.Contains(text, "DSML") {
		return nil, text, false
	}
	match := qoderDSMLCallsRe.FindStringSubmatchIndex(text)
	block := text
	if match != nil {
		block = text[match[2]:match[3]]
	}
	invokes := qoderDSMLInvokeRe.FindAllStringSubmatch(block, -1)
	if len(invokes) == 0 {
		return nil, text, false
	}
	calls := make([]map[string]any, 0, len(invokes))
	for _, inv := range invokes {
		name := strings.TrimSpace(inv[1])
		if name == "" {
			continue
		}
		params := map[string]any{}
		for _, p := range qoderDSMLParamRe.FindAllStringSubmatch(inv[2], -1) {
			params[p[1]] = strings.TrimSpace(p[2])
		}
		argsBytes, errMarshal := json.Marshal(params)
		if errMarshal != nil {
			continue
		}
		if len(allowedNames) > 0 {
			if _, ok := allowedNames[name]; !ok {
				return nil, text, false
			}
		}
		calls = append(calls, map[string]any{
			"id":   "call_" + QoderShortID(),
			"type": "function",
			"function": map[string]any{
				"name":      name,
				"arguments": string(argsBytes),
			},
		})
	}
	if len(calls) == 0 {
		return nil, text, false
	}
	clean := text
	if match != nil {
		clean = strings.TrimSpace(text[:match[0]] + " " + text[match[1]:])
	} else {
		first := qoderDSMLInvokeRe.FindStringIndex(text)
		if first != nil {
			start := first[0]
			if lt := strings.LastIndex(text[:start], "<"); lt >= 0 {
				start = lt
			}
			clean = strings.TrimSpace(text[:start])
		}
	}
	return calls, clean, true
}

// QoderParseToolCallTags parses pseudo <tool_call> tags.
func QoderParseToolCallTags(text string, allowedNames map[string]struct{}) ([]map[string]any, string, bool) {
	if !strings.Contains(strings.ToLower(text), "<tool_call") {
		return nil, text, false
	}
	spans := [][2]int{}
	calls := []map[string]any{}
	pos := 0
	for {
		loc := qoderToolCallOpenAttrRe.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[0]
		attrEnd := pos + loc[1]
		attrBody := ""
		if loc[2] >= 0 {
			attrBody = text[pos+loc[2] : pos+loc[3]]
		}
		attrName := ""
		if m := qoderToolCallAttrNameRe.FindStringSubmatch(attrBody); len(m) == 2 {
			attrName = strings.TrimSpace(m[1])
		}
		closeLoc := qoderToolCallCloseRe.FindStringIndex(text[attrEnd:])
		nextLoc := qoderToolCallOpenAttrRe.FindStringIndex(text[attrEnd:])
		var body string
		var end int
		if nextLoc != nil && (closeLoc == nil || nextLoc[0] < closeLoc[0]) {
			body = text[attrEnd : attrEnd+nextLoc[0]]
			end = attrEnd + nextLoc[0]
		} else if closeLoc != nil {
			body = text[attrEnd : attrEnd+closeLoc[0]]
			end = attrEnd + closeLoc[1]
		} else {
			body = text[attrEnd:]
			end = len(text)
		}
		call := qoderParseOneCallTag(body, attrName, allowedNames)
		if call != nil {
			calls = append(calls, call)
			spans = append(spans, [2]int{start, end})
		}
		pos = end
		if pos >= len(text) {
			break
		}
	}
	if len(calls) == 0 || len(allowedNames) == 0 {
		return nil, text, false
	}
	hasMarker := qoderLeakMarkerRe.MatchString(text)
	lead := strings.TrimSpace(strings.Trim(qoderLeakMarkerRe.ReplaceAllString(text[:spans[0][0]], ""), "` "))
	if !hasMarker && lead != "" {
		return nil, text, false
	}
	tail := strings.TrimSpace(strings.Trim(qoderLeakMarkerRe.ReplaceAllString(text[spans[len(spans)-1][1]:], ""), "` "))
	if tail != "" && (qoderLeakStructRe.MatchString(tail) || qoderToolCallOpenRe.MatchString(tail)) {
		return nil, text, false
	}
	if !hasMarker && tail != "" {
		return nil, text, false
	}
	var cleanBuilder strings.Builder
	cleanBuilder.Grow(len(text))
	cursor := 0
	for _, span := range spans {
		if span[0] > cursor {
			cleanBuilder.WriteString(text[cursor:span[0]])
		}
		if span[1] > cursor {
			cursor = span[1]
		}
	}
	if cursor < len(text) {
		cleanBuilder.WriteString(text[cursor:])
	}
	clean := strings.TrimSpace(qoderLeakMarkerRe.ReplaceAllString(cleanBuilder.String(), ""))
	return calls, clean, true
}

func qoderParseOneCallTag(body, attrName string, allowedNames map[string]struct{}) map[string]any {
	makeAllowed := func(name, args string) map[string]any {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil
		}
		if len(allowedNames) > 0 {
			if _, okDecl := allowedNames[name]; !okDecl {
				return nil
			}
		}
		return qoderMakeToolCall(name, args)
	}

	b := strings.TrimSpace(qoderStripJSONFence(body))
	if attrName != "" {
		b = strings.TrimLeft(b, "=: ")
		args := "{}"
		if b != "" {
			fixed, ok := qoderRepairArgsJSON(b)
			if !ok {
				return nil
			}
			args = fixed
		}
		return makeAllowed(attrName, args)
	}
	if b == "" {
		return nil
	}
	if strings.HasPrefix(b, "{") {
		fixed, ok := qoderRepairArgsJSON(b)
		if !ok {
			return nil
		}
		var obj map[string]any
		if errUnmarshal := json.Unmarshal([]byte(fixed), &obj); errUnmarshal != nil {
			return nil
		}
		name, _ := obj["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			return nil
		}
		for _, key := range []string{"arguments", "input", "args", "parameters"} {
			if val, exists := obj[key]; exists {
				if s, okStr := val.(string); okStr {
					fixedArgs, okRepair := qoderRepairArgsJSON(s)
					if !okRepair {
						return nil
					}
					if fixedArgs == "" {
						fixedArgs = "{}"
					}
					return makeAllowed(name, fixedArgs)
				}
				data, errMarshal := json.Marshal(val)
				if errMarshal != nil {
					return nil
				}
				return makeAllowed(name, string(data))
			}
		}
		return makeAllowed(name, "{}")
	}
	m := qoderToolCallLeadRe.FindStringSubmatch(b)
	if len(m) != 2 {
		return nil
	}
	name := strings.TrimRight(strings.TrimSpace(m[1]), ":")
	rest := strings.TrimLeft(b[len(m[0]):], ",:=")
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
		rest = strings.TrimSpace(rest[1 : len(rest)-1])
	}
	if rest == "" {
		return makeAllowed(name, "{}")
	}
	fixed, ok := qoderRepairArgsJSON(rest)
	if !ok {
		return nil
	}
	return makeAllowed(name, fixed)
}

func qoderMakeToolCall(name, args string) map[string]any {
	return map[string]any{
		"id":   "call_" + QoderShortID(),
		"type": "function",
		"function": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
}

// QoderOutsideFences removes fenced and inline Markdown code spans from text.
func QoderOutsideFences(text string) string {
	return qoderFenceRe.ReplaceAllString(text, "")
}

// QoderLeakGarbageOnly reports when text carries a leak marker with stray tags
// but no recoverable JSON structure.
func QoderLeakGarbageOnly(text string) bool {
	if !strings.Contains(text, QoderLeakMarker) && !strings.Contains(text, QoderLeakMarkerAlt) {
		return false
	}
	if qoderLeakStructRe.MatchString(text) {
		return false
	}
	return qoderLeakTagRe.MatchString(text)
}

// QoderLeakResiduePresent reports unrecovered tool-call marker residue.
func QoderLeakResiduePresent(text string) bool {
	if !strings.Contains(text, QoderLeakMarker) && !strings.Contains(text, QoderLeakMarkerAlt) {
		return false
	}
	if strings.Contains(text, "DSML") && strings.Contains(text, "<") {
		return true
	}
	if strings.Contains(text, "</") {
		return true
	}
	if qoderLeakFieldRe.MatchString(text) {
		return true
	}
	return strings.Contains(text, "<tool_call") || strings.Contains(text, `{"`)
}

// QoderDSMLResiduePresent reports unrecovered DSML tool-call residue.
func QoderDSMLResiduePresent(text string) bool {
	if !strings.Contains(text, "DSML") {
		return false
	}
	if qoderDSMLTokenRe.MatchString(text) {
		return true
	}
	return qoderLeakStructRe.MatchString(text) || qoderLeakTagRe.MatchString(text)
}

// QoderRecoveredToolCalls attempts to recover leaked/DSML/tag tool calls.
func QoderRecoveredToolCalls(text string, allowedNames map[string]struct{}) ([]map[string]any, string, bool) {
	calls, clean, _, ok := QoderRecoveredToolCallsWithKind(text, allowedNames)
	return calls, clean, ok
}

// QoderRecoveredToolCallsWithKind recovers leaked/DSML/tag tool calls and
// returns the recovery category ("leak" or "dsml") for metrics.
func QoderRecoveredToolCallsWithKind(text string, allowedNames map[string]struct{}) ([]map[string]any, string, string, bool) {
	if calls, clean, ok := QoderParseLeakedToolCalls(text, allowedNames); ok {
		return calls, clean, "leak", true
	}
	if calls, clean, ok := QoderParseDSMLToolCalls(text, allowedNames); ok {
		return calls, clean, "dsml", true
	}
	if calls, clean, ok := QoderParseToolCallTags(text, allowedNames); ok {
		return calls, clean, "leak", true
	}
	return nil, text, "", false
}

// QoderToolNamesFromBody extracts declared tool names from an OpenAI payload.
func QoderToolNamesFromBody(body []byte) map[string]struct{} {
	out := map[string]struct{}{}
	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return out
	}
	tools.ForEach(func(_, item gjson.Result) bool {
		name := strings.TrimSpace(item.Get("function.name").String())
		if name == "" {
			name = strings.TrimSpace(item.Get("name").String())
		}
		if name != "" {
			out[name] = struct{}{}
		}
		return true
	})
	return out
}

// QoderShortID returns a short random hex identifier for synthetic tool calls.
func QoderShortID() string {
	var raw [8]byte
	if _, errRead := rand.Read(raw[:]); errRead == nil {
		return hex.EncodeToString(raw[:])
	}
	sum := sha1.Sum([]byte(time.Now().String()))
	return hex.EncodeToString(sum[:4])
}

// QoderTruncateUTF8Head truncates s to at most maxBytes without splitting a
// multi-byte UTF-8 rune.
func QoderTruncateUTF8Head(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// QoderTruncateUTF8Tail keeps at most maxBytes from the end of s without
// splitting a multi-byte UTF-8 rune.
func QoderTruncateUTF8Tail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// QoderShrinkToolResult keeps UTF-8-safe head/tail slices with a fixed marker;
// fixed boundaries keep the prompt-cache prefix stable across turns.
func QoderShrinkToolResult(text string, keep int) string {
	if keep <= 0 || len(text) <= keep*2+200 {
		return text
	}
	if qoderIsCompleteJSON(text) && len(text) <= keep*4 {
		return text
	}
	head := QoderTruncateUTF8Head(text, keep)
	if nl := strings.LastIndex(head, "\n"); nl > len(head)/2 {
		head = head[:nl]
	}
	tail := QoderTruncateUTF8Tail(text, keep)
	if nl := strings.Index(tail, "\n"); nl != -1 && nl < len(tail)/2 {
		tail = tail[nl+1:]
	}
	const marker = "\n[[qoder: 已省略中间内容；需要完整内容请重新执行该命令]]\n"
	return head + marker + tail
}

func qoderIsCompleteJSON(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	return json.Valid([]byte(trimmed))
}

// QoderToolResultProtectedIndices protects the trailing tailN tool results.
func QoderToolResultProtectedIndices(messages []any, tailN int) map[int]struct{} {
	protected := map[int]struct{}{}
	if tailN <= 0 {
		return protected
	}
	indices := make([]int, 0, len(messages))
	for i, raw := range messages {
		if m, ok := raw.(map[string]any); ok {
			if role, _ := m["role"].(string); role == "tool" {
				indices = append(indices, i)
			}
		}
	}
	start := len(indices) - tailN
	if start < 0 {
		start = 0
	}
	for _, idx := range indices[start:] {
		protected[idx] = struct{}{}
	}
	return protected
}

var qoderRecoveryStats = struct {
	sync.Mutex
	leak int
	dsml int
}{}

// QoderNoteRecovery increments the in-process recovery counter for kind.
func QoderNoteRecovery(kind string) {
	qoderRecoveryStats.Lock()
	switch kind {
	case "leak":
		qoderRecoveryStats.leak++
	case "dsml":
		qoderRecoveryStats.dsml++
	}
	qoderRecoveryStats.Unlock()
}

// QoderRecoverySnapshot returns the in-process leak recovery counters.
func QoderRecoverySnapshot() map[string]int {
	qoderRecoveryStats.Lock()
	defer qoderRecoveryStats.Unlock()
	return map[string]int{"leak": qoderRecoveryStats.leak, "dsml": qoderRecoveryStats.dsml}
}

// QoderConversationTurnKey derives a deterministic per-turn key scoped to the
// account/caller, system prompt, model, and latest user message.
func QoderConversationTurnKey(messages []any, system, model, authScope string) string {
	lastUser := ""
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if role == "user" {
			lastUser = QoderTruncateRunes(QoderNormalizeMessageText(m), 400)
		}
	}
	if strings.TrimSpace(lastUser) == "" {
		return ""
	}
	sum := sha1.Sum([]byte(authScope + "\x00" + model + "\x00" + system + "\x00" + lastUser))
	return "turn:" + hex.EncodeToString(sum[:])
}

// QoderConversationWindowKey derives a deterministic conversation window key
// scoped to the account/caller, system prompt, model, and opening user message
// so unrelated clients or accounts starting with identical greetings do not
// collide on the same session_id.
func QoderConversationWindowKey(messages []any, system, model, authScope string) string {
	firstUser := ""
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if role == "user" {
			text := strings.TrimSpace(QoderNormalizeMessageText(m))
			if text != "" {
				firstUser = QoderTruncateRunes(text, 400)
				break
			}
		}
	}
	if firstUser == "" {
		return ""
	}
	sum := sha1.Sum([]byte(authScope + "\x00" + model + "\x00" + system + "\x00" + firstUser))
	return "win:" + hex.EncodeToString(sum[:])
}

// QoderSystemText returns the truncated first system/developer prompt text.
func QoderSystemText(messages []any) string {
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if role == "system" || role == "developer" {
			return QoderTruncateRunes(strings.TrimSpace(QoderNormalizeMessageText(m)), 200)
		}
	}
	return ""
}

// QoderTruncateRunes truncates text to at most limit Unicode runes.
func QoderTruncateRunes(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

func qoderAnyToString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	default:
		return fmt.Sprint(s)
	}
}

// QoderToolIDsComplete reports whether every tool message and tool_call carries
// a non-empty id. Structured history requires complete pairing.
func QoderToolIDsComplete(messages []any) bool {
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if role == "tool" {
			if strings.TrimSpace(qoderAnyToString(m["tool_call_id"])) == "" {
				return false
			}
			continue
		}
		if role == "assistant" {
			if calls, okCalls := m["tool_calls"].([]any); okCalls {
				for _, item := range calls {
					tc, okTC := item.(map[string]any)
					if !okTC || strings.TrimSpace(qoderAnyToString(tc["id"])) == "" {
						return false
					}
				}
			}
		}
	}
	return true
}

// QoderStructuredToolHistoryEnabled decides whether tool history is sent in
// structured form. Auto mode restricts it to whitelisted provider families.
func QoderStructuredToolHistoryEnabled(model, modelKey string, messages []any, cfgMode string) bool {
	if !QoderToolIDsComplete(messages) {
		return false
	}
	switch cfgMode {
	case "off":
		return false
	case "on":
		return true
	}
	for _, candidate := range []string{modelKey, model} {
		low := strings.ToLower(strings.TrimSpace(candidate))
		if low == "" {
			continue
		}
		for _, prefix := range []string{"qwen", "glm", "gm4", "gm5", "deepseek", "dfmodel", "minimax", "mmodel"} {
			if strings.HasPrefix(low, prefix) {
				return true
			}
		}
		if QoderIsKimiModel(model, modelKey) {
			return true
		}
	}
	return false
}

// QoderIsDeepSeekModel reports whether model/modelKey is a DeepSeek model.
func QoderIsDeepSeekModel(model, modelKey string) bool {
	for _, candidate := range []string{modelKey, model} {
		low := strings.ToLower(strings.TrimSpace(candidate))
		if low == "" {
			continue
		}
		if low == "dmodel" || low == "dfmodel" || strings.HasPrefix(low, "deepseek") || strings.Contains(low, "deepseek") {
			return true
		}
	}
	return false
}

// QoderIsKimiModel reports whether model/modelKey is a Kimi model.
func QoderIsKimiModel(model, modelKey string) bool {
	for _, candidate := range []string{modelKey, model} {
		low := strings.ToLower(strings.TrimSpace(candidate))
		if low == "" {
			continue
		}
		if low == "kmodel" || low == "kmodel_latest" {
			return true
		}
		if qoderKimiModelRe.MatchString(low) {
			return true
		}
	}
	return false
}

const QoderKimiToolProtocolPrompt = `[Tool protocol requirements]
When tools are available, use the native tool_calls channel for actual tool calls.
Historical tool-call text and tool-result messages are records, not output templates.
Do not repeat textual tool-call markers, XML/DSML tags, JSON call envelopes, or
Markdown fences as a substitute for a native tool call. Ordinary answers remain
ordinary text; the presence of tools does not require calling one.
For each tool call, arguments must encode one complete valid JSON object matching
that tool's declared parameters, required fields and value types. Use double-quoted
JSON keys and strings; escape inner quotes, backslashes, newlines, tabs and control
characters. Preserve code/file/command content exactly through JSON escaping.
Do not use Python literals, comments, trailing commas, NaN/Infinity, or expressions
as JSON values, or a JSON-encoded string instead of the arguments object.
Before emitting the call, check the full JSON syntax and schema. For long file writes
or edits, prefer smaller complete calls when the tool schema and task permit; never
truncate a JSON string/object. Do not claim execution until a tool result arrives.
[/Tool protocol requirements]`
