package common

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type antigravityToolPartRef struct {
	contentIdx int
	partIdx    int
	fieldKey   string
	name       string
	id         string
	hasID      bool
}

type antigravityToolExchange struct {
	calls     []antigravityToolPartRef
	responses []antigravityToolPartRef
}

// EnsureAntigravityClaudeFunctionCallIDs fills missing functionCall and
// functionResponse IDs for Antigravity Claude/Anthropic targets. Existing
// non-empty string IDs are preserved verbatim. Returns true when payload was
// modified.
func EnsureAntigravityClaudeFunctionCallIDs(modelName string, payload []byte) ([]byte, bool) {
	if len(payload) == 0 || !strings.Contains(strings.ToLower(modelName), "claude") {
		return payload, false
	}
	contents := gjson.GetBytes(payload, "request.contents")
	if !contents.Exists() || !contents.IsArray() {
		return payload, false
	}
	if !antigravityContentsHaveMissingToolIDs(contents) {
		return payload, false
	}
	exchanges, usedIDs, usedCallIDs := collectAntigravityToolExchanges(contents)
	if len(exchanges) == 0 {
		return payload, false
	}

	nextSeq := 0
	nextSyntheticID := func() string {
		for {
			nextSeq++
			candidate := fmt.Sprintf("call_%d", nextSeq)
			if _, exists := usedIDs[candidate]; !exists {
				usedIDs[candidate] = struct{}{}
				return candidate
			}
		}
	}

	type partCoord struct {
		contentIdx int
		partIdx    int
	}
	type partUpdate struct {
		fieldKey string
		id       string
	}
	updates := make(map[partCoord]partUpdate)
	recordUpdate := func(ref antigravityToolPartRef, id string) {
		if ref.hasID || id == "" {
			return
		}
		key := partCoord{contentIdx: ref.contentIdx, partIdx: ref.partIdx}
		updates[key] = partUpdate{fieldKey: ref.fieldKey, id: id}
	}

	for i := range exchanges {
		resolveAntigravityToolExchange(&exchanges[i], usedCallIDs, nextSyntheticID, recordUpdate)
	}
	if len(updates) == 0 {
		return payload, false
	}

	var contentItems [][]byte
	changed := false
	contentIdx := 0
	contents.ForEach(func(_, content gjson.Result) bool {
		currentIdx := contentIdx
		contentIdx++
		parts := content.Get("parts")
		if !content.IsObject() || !parts.IsArray() {
			contentItems = append(contentItems, []byte(content.Raw))
			return true
		}
		var partItems [][]byte
		partIdx := 0
		partsChanged := false
		parts.ForEach(func(_, part gjson.Result) bool {
			currentPart := partIdx
			partIdx++
			upd, ok := updates[partCoord{contentIdx: currentIdx, partIdx: currentPart}]
			if !ok {
				partItems = append(partItems, []byte(part.Raw))
				return true
			}
			updatedPart, errSet := sjson.SetBytes([]byte(part.Raw), upd.fieldKey+".id", upd.id)
			if errSet != nil {
				partItems = append(partItems, []byte(part.Raw))
				return true
			}
			partItems = append(partItems, updatedPart)
			partsChanged = true
			return true
		})
		if !partsChanged {
			contentItems = append(contentItems, []byte(content.Raw))
			return true
		}
		updatedContent, errSet := sjson.SetRawBytes([]byte(content.Raw), "parts", joinRawArray(partItems))
		if errSet != nil {
			contentItems = append(contentItems, []byte(content.Raw))
			return true
		}
		contentItems = append(contentItems, updatedContent)
		changed = true
		return true
	})
	if !changed {
		return payload, false
	}
	updated, errSet := sjson.SetRawBytes(payload, "request.contents", joinRawArray(contentItems))
	if errSet != nil {
		return payload, false
	}
	return updated, true
}

func joinRawArray(items [][]byte) []byte {
	out := make([]byte, 0, 2+len(items)*64)
	out = append(out, '[')
	for i, item := range items {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, item...)
	}
	out = append(out, ']')
	return out
}

func antigravityToolTurnRoles(content gjson.Result) (allowCall, allowResp bool) {
	role := strings.ToLower(strings.TrimSpace(content.Get("role").String()))
	allowCall = role == "model" || role == "assistant" || role == ""
	allowResp = role == "user" || role == "function" || role == ""
	return allowCall, allowResp
}

func antigravityToolPartObj(part gjson.Result, allowCall, allowResp bool) (isCall bool, fieldKey string, obj gjson.Result, ok bool) {
	if !part.IsObject() {
		return false, "", gjson.Result{}, false
	}
	if allowCall {
		if fc := part.Get("functionCall"); fc.IsObject() {
			return true, "functionCall", fc, true
		}
		if fc := part.Get("function_call"); fc.IsObject() {
			return true, "function_call", fc, true
		}
	}
	if allowResp {
		if fr := part.Get("functionResponse"); fr.IsObject() {
			return false, "functionResponse", fr, true
		}
		if fr := part.Get("function_response"); fr.IsObject() {
			return false, "function_response", fr, true
		}
	}
	return false, "", gjson.Result{}, false
}

func antigravityToolID(obj gjson.Result) (string, bool) {
	idRes := obj.Get("id")
	if idRes.Type != gjson.String || idRes.String() == "" {
		return "", false
	}
	return idRes.String(), true
}

func antigravityContentsHaveMissingToolIDs(contents gjson.Result) bool {
	hasMissing := false
	contents.ForEach(func(_, content gjson.Result) bool {
		if !content.IsObject() {
			return true
		}
		parts := content.Get("parts")
		if !parts.IsArray() {
			return true
		}
		allowCall, allowResp := antigravityToolTurnRoles(content)
		if !allowCall && !allowResp {
			return true
		}
		parts.ForEach(func(_, part gjson.Result) bool {
			_, _, obj, ok := antigravityToolPartObj(part, allowCall, allowResp)
			if !ok {
				return true
			}
			if _, hasID := antigravityToolID(obj); !hasID {
				hasMissing = true
				return false
			}
			return true
		})
		return !hasMissing
	})
	return hasMissing
}

func collectAntigravityToolExchanges(contents gjson.Result) ([]antigravityToolExchange, map[string]struct{}, map[string]struct{}) {
	var exchanges []antigravityToolExchange
	usedIDs := make(map[string]struct{})
	usedCallIDs := make(map[string]struct{})

	var current *antigravityToolExchange
	flushCurrent := func() {
		if current != nil {
			exchanges = append(exchanges, *current)
			current = nil
		}
	}

	contentIdx := 0
	contents.ForEach(func(_, content gjson.Result) bool {
		currentContent := contentIdx
		contentIdx++
		if !content.IsObject() {
			flushCurrent()
			return true
		}
		parts := content.Get("parts")
		if !parts.IsArray() {
			flushCurrent()
			return true
		}

		allowCall, allowResp := antigravityToolTurnRoles(content)
		var turnCalls []antigravityToolPartRef
		var turnResps []antigravityToolPartRef

		partIdx := 0
		parts.ForEach(func(_, part gjson.Result) bool {
			currentPart := partIdx
			partIdx++
			isCall, fieldKey, obj, ok := antigravityToolPartObj(part, allowCall, allowResp)
			if !ok {
				return true
			}
			id, hasID := antigravityToolID(obj)
			if hasID {
				usedIDs[id] = struct{}{}
				if isCall {
					usedCallIDs[id] = struct{}{}
				}
			}
			ref := antigravityToolPartRef{
				contentIdx: currentContent,
				partIdx:    currentPart,
				fieldKey:   fieldKey,
				name:       strings.TrimSpace(obj.Get("name").String()),
				id:         id,
				hasID:      hasID,
			}
			if isCall {
				turnCalls = append(turnCalls, ref)
			} else {
				turnResps = append(turnResps, ref)
			}
			return true
		})

		switch {
		case len(turnCalls) > 0 && len(turnResps) == 0:
			if current != nil && len(current.responses) == 0 {
				current.calls = append(current.calls, turnCalls...)
			} else {
				flushCurrent()
				current = &antigravityToolExchange{calls: turnCalls}
			}
		case len(turnResps) > 0 && len(turnCalls) == 0:
			if current != nil {
				current.responses = append(current.responses, turnResps...)
			} else {
				exchanges = append(exchanges, antigravityToolExchange{responses: turnResps})
			}
		case len(turnCalls) > 0 && len(turnResps) > 0:
			flushCurrent()
			exchanges = append(exchanges, antigravityToolExchange{calls: turnCalls, responses: turnResps})
		default:
			flushCurrent()
		}
		return true
	})
	flushCurrent()
	return exchanges, usedIDs, usedCallIDs
}

// resolveAntigravityToolExchange pairs calls with responses inside one exchange.
// Explicit matching IDs are preserved; single-sided IDs are copied to the paired
// side; unmatched ID-less calls/responses get fresh synthetic IDs. Pairing is
// greedy in FIFO order with exact-name preference so parallel calls line up with
// their results.
func resolveAntigravityToolExchange(
	ex *antigravityToolExchange,
	usedCallIDs map[string]struct{},
	nextSyntheticID func() string,
	recordUpdate func(antigravityToolPartRef, string),
) {
	callMatched := make([]bool, len(ex.calls))
	respMatched := make([]bool, len(ex.responses))

	canPair := func(call, resp antigravityToolPartRef) bool {
		// Never pair two items with conflicting explicit IDs: explicit IDs are
		// preserved verbatim, so pairing them would be a no-op that steals them
		// from ID-less counterparts in the same exchange.
		if call.hasID && resp.hasID {
			return false
		}
		// Avoid copying a response ID onto an ID-less call when another call
		// already owns that ID (Anthropic rejects duplicate tool_use IDs).
		if !call.hasID && resp.hasID {
			if _, used := usedCallIDs[resp.id]; used {
				return false
			}
		}
		return true
	}

	pair := func(cIdx, rIdx int) {
		call := ex.calls[cIdx]
		resp := ex.responses[rIdx]
		callMatched[cIdx] = true
		respMatched[rIdx] = true
		switch {
		case call.hasID && !resp.hasID:
			recordUpdate(resp, call.id)
		case !call.hasID && resp.hasID:
			if _, used := usedCallIDs[resp.id]; used {
				newID := nextSyntheticID()
				usedCallIDs[newID] = struct{}{}
				recordUpdate(call, newID)
				return
			}
			usedCallIDs[resp.id] = struct{}{}
			recordUpdate(call, resp.id)
		case !call.hasID && !resp.hasID:
			newID := nextSyntheticID()
			usedCallIDs[newID] = struct{}{}
			recordUpdate(call, newID)
			recordUpdate(resp, newID)
		}
	}

	// Step 1: lock explicit exact-ID pairs.
	for rIdx, resp := range ex.responses {
		if !resp.hasID {
			continue
		}
		for cIdx, call := range ex.calls {
			if callMatched[cIdx] || !call.hasID {
				continue
			}
			if call.id == resp.id {
				callMatched[cIdx] = true
				respMatched[rIdx] = true
				break
			}
		}
	}

	// Step 2: prefer exact-name matches among remaining calls/responses.
	for rIdx, resp := range ex.responses {
		if respMatched[rIdx] || resp.name == "" {
			continue
		}
		for cIdx, call := range ex.calls {
			if callMatched[cIdx] || call.name != resp.name || !canPair(call, resp) {
				continue
			}
			pair(cIdx, rIdx)
			break
		}
	}

	// Step 3: pair remaining compatible items in FIFO order.
	for cIdx, call := range ex.calls {
		if callMatched[cIdx] {
			continue
		}
		for rIdx, resp := range ex.responses {
			if respMatched[rIdx] || !canPair(call, resp) {
				continue
			}
			pair(cIdx, rIdx)
			break
		}
	}

	// Step 4: synthesize unique IDs for remaining ID-less calls and responses.
	for cIdx, call := range ex.calls {
		if callMatched[cIdx] || call.hasID {
			continue
		}
		newID := nextSyntheticID()
		usedCallIDs[newID] = struct{}{}
		recordUpdate(call, newID)
	}
	for rIdx, resp := range ex.responses {
		if respMatched[rIdx] || resp.hasID {
			continue
		}
		recordUpdate(resp, nextSyntheticID())
	}
}
