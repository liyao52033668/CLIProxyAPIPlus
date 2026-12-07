package common

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// IsGeminiThoughtPart reports whether a Gemini part contains hidden model thought.
func IsGeminiThoughtPart(part gjson.Result) bool {
	return part.Get("thought").Bool()
}

// HasAntigravityResponsePayload reports whether a chunk carries actual generated
// content or non-zero output token accounting. Presence alone is not enough: an
// envelope such as `{}`, `{"response":{}}`, `{"response":{"candidates":[]}}`, or
// a signature-only empty-text part with zero output tokens must not count as a
// started stream, otherwise a keepalive or zero-output event would be enough to
// finalize a stream that produced nothing.
func HasAntigravityResponsePayload(rawJSON []byte) bool {
	for _, path := range []string{"response.candidates", "candidates"} {
		candidates := gjson.GetBytes(rawJSON, path)
		if !candidates.IsArray() {
			continue
		}
		for _, cand := range candidates.Array() {
			if strings.TrimSpace(cand.Get("finishReason").String()) != "" {
				return true
			}
			if chunks := cand.Get("groundingMetadata.groundingChunks"); chunks.IsArray() && len(chunks.Array()) > 0 {
				return true
			}
			for _, part := range cand.Get("content.parts").Array() {
				// A thought draft image is intermediate output, not a deliverable
				// answer, so it must not start the stream on its own.
				hasVisibleInlineData := !part.Get("thought").Bool() &&
					(part.Get("inlineData.data").String() != "" || part.Get("inline_data.data").String() != "")
				if part.Get("text").String() != "" ||
					part.Get("functionCall").Exists() || part.Get("function_call").Exists() ||
					hasVisibleInlineData ||
					part.Get("fileData").Exists() || part.Get("file_data").Exists() ||
					part.Get("executableCode").Exists() || part.Get("executable_code").Exists() ||
					part.Get("codeExecutionResult").Exists() || part.Get("code_execution_result").Exists() {
					return true
				}
			}
		}
	}
	// FilterSSEUsageMetadata renames non-terminal usage to cpaUsageMetadata before
	// the translator sees it, so both spellings must be accepted.
	for _, path := range []string{
		"response.usageMetadata", "response.cpaUsageMetadata",
		"usageMetadata", "cpaUsageMetadata",
	} {
		if usage := gjson.GetBytes(rawJSON, path); usage.IsObject() {
			if usage.Get("candidatesTokenCount").Int() > 0 || usage.Get("thoughtsTokenCount").Int() > 0 || usage.Get("promptTokenCount").Int() > 0 {
				return true
			}
		}
	}
	return false
}

// MergeAdjacentGeminiContents merges consecutive user Content turns.
// Mid-conversation system messages in Claude requests are downgraded to user
// reminder turns. When followed or preceded by other user turns or tool results,
// their parts are merged into a single user turn.
// Consecutive model turns are strictly kept unmerged to avoid shifting part
// indices and breaking cryptographic thought signatures and reasoning replay.
func MergeAdjacentGeminiContents(contents [][]byte) [][]byte {
	if len(contents) <= 1 {
		return contents
	}
	merged := make([][]byte, 0, len(contents))
	for _, content := range contents {
		if len(content) == 0 {
			continue
		}
		role := gjson.GetBytes(content, "role").String()
		partsResult := gjson.GetBytes(content, "parts")
		if !partsResult.IsArray() || len(partsResult.Array()) == 0 {
			continue
		}
		if len(merged) > 0 {
			lastIndex := len(merged) - 1
			lastJSON := merged[lastIndex]
			lastRole := gjson.GetBytes(lastJSON, "role").String()
			if lastRole == "user" && role == "user" {
				lastParts := gjson.GetBytes(lastJSON, "parts").Array()
				combinedParts := make([][]byte, 0, len(lastParts)+len(partsResult.Array()))
				for _, p := range lastParts {
					combinedParts = append(combinedParts, []byte(p.Raw))
				}
				for _, p := range partsResult.Array() {
					combinedParts = append(combinedParts, []byte(p.Raw))
				}
				combinedParts = ReorderGeminiUserParts(combinedParts)
				updated, err := sjson.SetRawBytes(lastJSON, "parts", JoinRawArray(combinedParts))
				if err == nil {
					merged[lastIndex] = updated
					continue
				}
			}
		}
		merged = append(merged, content)
	}
	return merged
}

// ContentHasGeminiFunctionResponse reports whether a Gemini content turn contains any functionResponse part.
func ContentHasGeminiFunctionResponse(content []byte) bool {
	return GeminiPartsHaveFunctionResponse(gjson.GetBytes(content, "parts"))
}

// GeminiPartsHaveFunctionCall reports whether a parsed Gemini parts array contains
// any functionCall part, accepting both camelCase and snake_case spellings.
func GeminiPartsHaveFunctionCall(parts gjson.Result) bool {
	hasFC := false
	parts.ForEach(func(_, part gjson.Result) bool {
		if part.Get("functionCall").Exists() || part.Get("function_call").Exists() {
			hasFC = true
			return false
		}
		return true
	})
	return hasFC
}

// GeminiPartsHaveFunctionResponse reports whether a parsed Gemini parts array contains
// any functionResponse part, accepting both camelCase and snake_case spellings.
func GeminiPartsHaveFunctionResponse(parts gjson.Result) bool {
	hasFR := false
	parts.ForEach(func(_, part gjson.Result) bool {
		if part.Get("functionResponse").Exists() || part.Get("function_response").Exists() {
			hasFR = true
			return false
		}
		return true
	})
	return hasFR
}

// GeminiPartFunctionCall returns the functionCall or snake_case function_call object from a Gemini part.
func GeminiPartFunctionCall(part gjson.Result) gjson.Result {
	if fc := part.Get("functionCall"); fc.Exists() {
		return fc
	}
	return part.Get("function_call")
}

// GeminiPartFunctionResponse returns the functionResponse or snake_case function_response object from a Gemini part.
func GeminiPartFunctionResponse(part gjson.Result) gjson.Result {
	if fr := part.Get("functionResponse"); fr.Exists() {
		return fr
	}
	return part.Get("function_response")
}

// NormalizeGeminiTurnRole maps a Gemini content role to "user" or "assistant",
// inferring missing or unrecognized roles from functionCall/functionResponse parts
// or alternating from previousRole.
func NormalizeGeminiTurnRole(rawRole string, parts gjson.Result, previousRole string) string {
	switch strings.ToLower(strings.TrimSpace(rawRole)) {
	case "model", "assistant":
		return "assistant"
	case "user", "function", "tool":
		return "user"
	default:
		if GeminiPartsHaveFunctionCall(parts) {
			return "assistant"
		}
		if GeminiPartsHaveFunctionResponse(parts) {
			return "user"
		}
		if previousRole == "user" {
			return "assistant"
		}
		return "user"
	}
}

// ReorderGeminiUserParts reorders parts within a Gemini user turn so that
// text parts (such as prompt text and system reminders) precede functionResponse
// parts. This resolves upstream provider validation failures (such as Google Cloud
// Vertex AI returning 400 "Requests ending with a model turn are not supported" when
// functionResponse is followed by text in the same turn).
func ReorderGeminiUserParts(parts [][]byte) [][]byte {
	hasFR := false
	hasTrailingText := false
	for _, p := range parts {
		isFR := gjson.GetBytes(p, "functionResponse").Exists() || gjson.GetBytes(p, "function_response").Exists()
		if isFR {
			hasFR = true
		} else if hasFR && gjson.GetBytes(p, "text").Exists() {
			hasTrailingText = true
			break
		}
	}
	if !hasFR || !hasTrailingText {
		return parts
	}

	promptParts := make([][]byte, 0, len(parts))
	toolParts := make([][]byte, 0, len(parts))
	for _, p := range parts {
		if gjson.GetBytes(p, "text").Exists() {
			promptParts = append(promptParts, p)
		} else {
			toolParts = append(toolParts, p)
		}
	}
	return append(promptParts, toolParts...)
}

// geminiAlignCallRef identifies a functionCall or functionResponse for pairing.
type geminiAlignCallRef struct {
	id   string
	name string
}

// AlignGeminiFunctionResponses aligns functionResponse parts in a non-model turn
// to the order of the preceding model turn's functionCall parts while preserving
// the indices and relative order of any non-functionResponse parts. If a complete
// one-to-one match is unavailable or the responses are already aligned, the turn
// is left unchanged.
func AlignGeminiFunctionResponses(contents [][]byte) [][]byte {
	if len(contents) <= 1 {
		return contents
	}

	var pending []geminiAlignCallRef
	// out is built by appending, never by overwriting a pre-sized slice, so the
	// no-copy invariant guard sees no in-place byte write.
	var out [][]byte
	aligned := false
	for _, content := range contents {
		if len(content) == 0 {
			pending = nil
			out = append(out, content)
			continue
		}
		role := strings.ToLower(strings.TrimSpace(gjson.GetBytes(content, "role").String()))
		if role != "model" && len(pending) == 0 {
			out = append(out, content)
			continue
		}
		parts := gjson.GetBytes(content, "parts")
		if !parts.IsArray() || !parts.Get("0").Exists() {
			pending = nil
			out = append(out, content)
			continue
		}

		if role == "model" {
			var calls []geminiAlignCallRef
			hasResponse := false
			parts.ForEach(func(_, part gjson.Result) bool {
				if GeminiPartFunctionResponse(part).Exists() {
					hasResponse = true
					return false
				}
				if fc := GeminiPartFunctionCall(part); fc.Exists() {
					calls = append(calls, geminiAlignCallRef{
						id:   fc.Get("id").String(),
						name: strings.TrimSpace(fc.Get("name").String()),
					})
				}
				return true
			})
			// Single-call turns can never be out of order; only track parallel call groups.
			if len(calls) > 1 && !hasResponse {
				pending = calls
			} else {
				pending = nil
			}
			out = append(out, content)
			continue
		}

		var responseIndices []int
		var responses []geminiAlignCallRef
		hasCall := false
		partIdx := 0
		parts.ForEach(func(_, part gjson.Result) bool {
			if GeminiPartFunctionCall(part).Exists() {
				hasCall = true
				return false
			}
			if fr := GeminiPartFunctionResponse(part); fr.Exists() {
				if responses == nil {
					responseIndices = make([]int, 0, len(pending))
					responses = make([]geminiAlignCallRef, 0, len(pending))
				}
				responseIndices = append(responseIndices, partIdx)
				responses = append(responses, geminiAlignCallRef{
					id:   fr.Get("id").String(),
					name: strings.TrimSpace(fr.Get("name").String()),
				})
			}
			partIdx++
			return true
		})

		if hasCall {
			pending = nil
			out = append(out, content)
			continue
		}
		if len(responses) == 0 {
			out = append(out, content)
			continue
		}

		if len(responses) == len(pending) {
			if order, changed := matchGeminiFunctionResponseOrder(responses, pending); changed {
				partList := parts.Array()
				orderedParts := make([][]byte, len(partList))
				for pIdx, part := range partList {
					orderedParts[pIdx] = []byte(part.Raw)
				}
				for slotIdx, srcResponseIdx := range order {
					orderedParts[responseIndices[slotIdx]] = []byte(partList[responseIndices[srcResponseIdx]].Raw)
				}
				if reordered, errSet := sjson.SetRawBytes(content, "parts", JoinRawArray(orderedParts)); errSet == nil {
					out = append(out, reordered)
					aligned = true
					pending = nil
					continue
				}
			}
		}

		pending = nil
		out = append(out, content)
	}

	if !aligned {
		return contents
	}
	return out
}

// matchGeminiFunctionResponseOrder returns the permutation that reorders
// responses into pending order. The boolean reports whether reordering is
// required; false also covers an unmatchable set.
func matchGeminiFunctionResponseOrder(responses, pending []geminiAlignCallRef) ([]int, bool) {
	if len(responses) != len(pending) || len(responses) <= 1 {
		return nil, false
	}

	alreadyAligned := true
	for i, call := range pending {
		resp := responses[i]
		if call.id != "" {
			if resp.id != call.id || (call.name != "" && resp.name != "" && resp.name != call.name) {
				alreadyAligned = false
				break
			}
		} else if call.name != "" && resp.name != call.name {
			alreadyAligned = false
			break
		}
	}
	if alreadyAligned {
		return nil, false
	}

	used := make([]bool, len(responses))
	order := make([]int, len(pending))
	matched := make([]bool, len(pending))

	// First pass: prefer exact (id, name) matches.
	for slot, call := range pending {
		if call.id == "" || call.name == "" {
			continue
		}
		for respIdx, resp := range responses {
			if !used[respIdx] && resp.id == call.id && resp.name == call.name {
				used[respIdx] = true
				order[slot] = respIdx
				matched[slot] = true
				break
			}
		}
	}

	// Second pass: match remaining calls with non-empty id by id.
	for slot, call := range pending {
		if matched[slot] || call.id == "" {
			continue
		}
		for respIdx, resp := range responses {
			if !used[respIdx] && resp.id == call.id {
				used[respIdx] = true
				order[slot] = respIdx
				matched[slot] = true
				break
			}
		}
	}

	// Third pass: match remaining id-less calls by name.
	for slot, call := range pending {
		if matched[slot] || call.id != "" || call.name == "" {
			continue
		}
		for respIdx, resp := range responses {
			if !used[respIdx] && resp.name == call.name {
				used[respIdx] = true
				order[slot] = respIdx
				matched[slot] = true
				break
			}
		}
	}

	changed := false
	for slot := range pending {
		if !matched[slot] {
			return nil, false
		}
		if order[slot] != slot {
			changed = true
		}
	}
	return order, changed
}

// MergeAdjacentGeminiUserContents merges consecutive user Content turns,
// but leaves turns containing functionResponse unmerged to preserve tool-call/response boundaries.
func MergeAdjacentGeminiUserContents(contents [][]byte) [][]byte {
	if len(contents) <= 1 {
		return contents
	}
	merged := make([][]byte, 0, len(contents))
	for _, content := range contents {
		if len(content) == 0 {
			continue
		}
		role := gjson.GetBytes(content, "role").String()
		partsResult := gjson.GetBytes(content, "parts")
		if !partsResult.IsArray() || partsResult.Raw == "[]" || !partsResult.Get("0").Exists() {
			continue
		}
		if len(merged) > 0 {
			lastIndex := len(merged) - 1
			lastJSON := merged[lastIndex]
			lastRole := gjson.GetBytes(lastJSON, "role").String()
			if lastRole == "user" && role == "user" && !ContentHasGeminiFunctionResponse(lastJSON) && !ContentHasGeminiFunctionResponse(content) {
				lastParts := gjson.GetBytes(lastJSON, "parts").Array()
				currentParts := partsResult.Array()
				combinedParts := make([][]byte, 0, len(lastParts)+len(currentParts))
				for _, p := range lastParts {
					combinedParts = append(combinedParts, []byte(p.Raw))
				}
				for _, p := range currentParts {
					combinedParts = append(combinedParts, []byte(p.Raw))
				}
				updated, err := sjson.SetRawBytes(lastJSON, "parts", JoinRawArray(combinedParts))
				if err == nil {
					merged[lastIndex] = updated
					continue
				}
			}
		}
		merged = append(merged, content)
	}
	return merged
}

// ContainsJSONRef reports whether value (recursively) contains a string-valued "$ref" property.
func ContainsJSONRef(value gjson.Result) bool {
	if !value.IsObject() && !value.IsArray() {
		return false
	}
	found := false
	value.ForEach(func(key, child gjson.Result) bool {
		if value.IsObject() && key.String() == "$ref" && child.Type == gjson.String {
			found = true
			return false
		}
		if ContainsJSONRef(child) {
			found = true
			return false
		}
		return true
	})
	return found
}

// SetGeminiFunctionResponseResult sets the Gemini functionResponse result or response field.
// If the result contains a JSON Schema or OpenAPI "$ref" property with a string value, it is
// preserved as opaque JSON text with sjson.SetBytes. This prevents Gemini/Vertex AI from
// interpreting "$ref" as a reference to a media part in function_response.parts and rejecting
// the request with HTTP 400.
// If path points to "functionResponse.response" or "response", a stringified result is placed
// under the ".result" child object to satisfy Gemini's requirement that "response" is an object.
func SetGeminiFunctionResponseResult(part []byte, path string, result gjson.Result) []byte {
	if !result.Exists() {
		part, _ = sjson.SetBytes(part, path, "")
		return part
	}
	if ContainsJSONRef(result) {
		targetPath := path
		if strings.HasSuffix(path, "response") {
			targetPath = path + ".result"
		}
		part, _ = sjson.SetBytes(part, targetPath, result.Raw)
		return part
	}
	part, _ = sjson.SetRawBytes(part, path, []byte(result.Raw))
	return part
}

// SetGeminiFunctionResponseRaw is a convenience wrapper around SetGeminiFunctionResponseResult
// for raw JSON strings.
func SetGeminiFunctionResponseRaw(part []byte, path string, rawJSON string) []byte {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		part, _ = sjson.SetBytes(part, path, "")
		return part
	}
	return SetGeminiFunctionResponseResult(part, path, gjson.Parse(trimmed))
}
