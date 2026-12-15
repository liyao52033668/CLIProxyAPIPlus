package responses

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	translatorcommon "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type claudeToResponsesState struct {
	Seq              int
	ResponseID       string
	CreatedAt        int64
	CurrentMsgID     string
	CurrentFCID      string
	InTextBlock      bool
	InFuncBlock      bool
	FuncArgsBuf      map[int]*strings.Builder // index -> args
	FuncInitialInput map[int]string
	// function call bookkeeping for output aggregation
	FuncNames   map[int]string // index -> function name
	FuncCallIDs map[int]string // index -> call id
	FuncCustom  map[int]bool   // index -> freeform custom tool
	// FuncItemAdded marks tool_search_call items whose added event was already
	// emitted and that carry no argument deltas.
	FuncItemAdded map[int]bool
	// tool metadata cached from the request (computed once per stream)
	CustomToolNames map[string]struct{}
	// message text aggregation
	TextBuf        strings.Builder
	CurrentTextBuf strings.Builder
	TextBuffer     translatorcommon.ContentBlockTextBuffer
	// reasoning state
	ReasoningActive    bool
	ReasoningItemID    string
	ReasoningBuf       strings.Builder
	ReasoningBuffer    translatorcommon.ContentBlockTextBuffer
	ReasoningEnc       string
	ReasoningPartAdded bool
	ReasoningIndex     int
	// server-side web search state: a Claude server_tool_use block and its
	// web_search_tool_result block fold into one Responses web_search_call item.
	WebSearchByBlock  map[int]*claudeResponsesWebSearchItem
	WebSearchByToolID map[string]*claudeResponsesWebSearchItem
	WebSearchItems    []*claudeResponsesWebSearchItem
	// usage aggregation
	InputTokens  int64
	OutputTokens int64
	UsageSeen    bool
	// terminal stop reason from message_delta (e.g. "max_tokens", "end_turn")
	StopReason string
}

type claudeResponsesWebSearchItem struct {
	ToolUseID   string
	OutputIndex int
	InputBuf    strings.Builder
	Results     []byte
	Emitted     bool
}

func (item *claudeResponsesWebSearchItem) render() []byte {
	return buildResponsesWebSearchCallItem(item.ToolUseID, claudeWebSearchQuery(item.InputBuf.String()), item.Results)
}

var dataTag = []byte("data:")

// ClaudeResponsesRedactedThinkingPrefix marks a Responses reasoning item whose
// encrypted_content carries an Anthropic redacted_thinking payload instead of a
// thinking signature. Responses has no redacted reasoning item type, and
// Anthropic requires redacted_thinking blocks to be replayed verbatim, so the
// payload rides in encrypted_content behind this marker and is restored on the
// way back. The marker is not a valid signature for any provider, so a foreign
// upstream drops the block instead of replaying an unusable value.
const ClaudeResponsesRedactedThinkingPrefix = "claude-redacted-thinking:"

// claudeReasoningCarrier returns the encrypted_content value for the Responses
// reasoning item that mirrors a Claude thinking or redacted_thinking block.
// Streaming thinking blocks usually announce an empty signature and fill it in
// through signature_delta, so an empty result here is expected and later
// replaced.
func claudeReasoningCarrier(contentBlock gjson.Result) string {
	if contentBlock.Get("type").String() == "redacted_thinking" {
		if data := contentBlock.Get("data"); data.Exists() && data.String() != "" {
			return ClaudeResponsesRedactedThinkingPrefix + data.String()
		}
		return ""
	}
	if signature := contentBlock.Get("signature"); signature.Exists() {
		return signature.String()
	}
	return ""
}

func pickRequestJSON(originalRequestRawJSON, requestRawJSON []byte) []byte {
	if len(originalRequestRawJSON) > 0 && gjson.ValidBytes(originalRequestRawJSON) {
		return originalRequestRawJSON
	}
	if len(requestRawJSON) > 0 && gjson.ValidBytes(requestRawJSON) {
		return requestRawJSON
	}
	return nil
}

// applyResponsesFunctionCallNamespaceFields rewrites a Responses function_call
// or custom_tool_call item so its name (and namespace, when applicable) carry
// the original client-facing tool identity. Claude only ever sees the
// Claude-safe name the request translator declared, which may be a sanitized
// spelling or a disambiguated hash of the original one; without this mapping
// the client could not match the call back to its own tool declarations.
func applyResponsesFunctionCallNamespaceFields(item []byte, requestRawJSON []byte, qualifiedName string, itemPath string) []byte {
	name, namespace := splitResponsesQualifiedFunctionCallFromRequest(requestRawJSON, qualifiedName)
	return translatorcommon.SetResponsesToolCallIdentity(item, name, namespace, itemPath)
}

// isToolSearchToolName reports whether a Claude tool name maps to the client
// tool_search declaration in the request.
func isToolSearchToolName(requestRawJSON []byte, name string) bool {
	if !ClientToolSearchEnabled() {
		return false
	}
	root := gjson.ParseBytes(requestRawJSON)
	winners := responsesToolWinners(root, ClientToolSearchEnabled())
	descriptor, ok := winners[responsesToolSearchType]
	if !ok || !descriptor.clientSearch {
		return false
	}
	claudeName := buildClaudeToolNames(root, ClientToolSearchEnabled()).claudeName(responsesToolSearchType)
	return name == claudeName
}

func emitEvent(event string, payload []byte) []byte {
	return translatorcommon.SSEEventData(event, payload)
}

// startWebSearch opens the Responses item that stands for a Claude server-side
// search block. output_index is the Claude content block index, matching how the
// other item types are indexed in this translator.
func (st *claudeToResponsesState) startWebSearch(blockIndex int, toolUseID string) *claudeResponsesWebSearchItem {
	item := &claudeResponsesWebSearchItem{ToolUseID: toolUseID, OutputIndex: blockIndex}
	st.WebSearchByBlock[blockIndex] = item
	st.WebSearchByToolID[toolUseID] = item
	st.WebSearchItems = append(st.WebSearchItems, item)
	return item
}

// finalizeWebSearch emits output_item.done once the result block has been seen,
// or at message_stop when the turn ended without one.
func (st *claudeToResponsesState) finalizeWebSearch(item *claudeResponsesWebSearchItem, nextSeq func() int) [][]byte {
	if item == nil || item.Emitted {
		return nil
	}
	item.Emitted = true
	done := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{}}`)
	done, _ = sjson.SetBytes(done, "sequence_number", nextSeq())
	done, _ = sjson.SetBytes(done, "output_index", item.OutputIndex)
	done, _ = sjson.SetRawBytes(done, "item", item.render())
	return [][]byte{emitEvent("response.output_item.done", done)}
}

// ConvertClaudeResponseToOpenAIResponses converts Claude SSE to OpenAI Responses SSE events.
func ConvertClaudeResponseToOpenAIResponses(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	if *param == nil {
		*param = &claudeToResponsesState{FuncArgsBuf: make(map[int]*strings.Builder), FuncNames: make(map[int]string), FuncCallIDs: make(map[int]string), FuncCustom: make(map[int]bool), WebSearchByBlock: make(map[int]*claudeResponsesWebSearchItem), WebSearchByToolID: make(map[string]*claudeResponsesWebSearchItem)}
	}
	st := (*param).(*claudeToResponsesState)

	// Expect `data: {..}` from Claude clients
	if !bytes.HasPrefix(rawJSON, dataTag) {
		return [][]byte{}
	}
	rawJSON = bytes.TrimSpace(rawJSON[5:])
	root := gjson.ParseBytes(rawJSON)
	// Compute the custom-tool set once per stream and reuse it across chunks;
	// rescans of the tool graph per chunk are wasted work.
	requestForToolMetadata := pickRequestJSON(originalRequestRawJSON, requestRawJSON)
	if st.CustomToolNames == nil {
		st.CustomToolNames = responsesCustomToolNames(requestForToolMetadata)
	}
	customToolNames := st.CustomToolNames
	ev := root.Get("type").String()
	var out [][]byte

	nextSeq := func() int { st.Seq++; return st.Seq }

	switch ev {
	case "message_start":
		if msg := root.Get("message"); msg.Exists() {
			st.ResponseID = msg.Get("id").String()
			st.CreatedAt = time.Now().Unix()
			// Reset per-message aggregation state
			st.TextBuf.Reset()
			st.CurrentTextBuf.Reset()
			st.ReasoningBuf.Reset()
			st.ReasoningActive = false
			st.InTextBlock = false
			st.InFuncBlock = false
			st.CurrentMsgID = ""
			st.CurrentFCID = ""
			st.ReasoningItemID = ""
			st.ReasoningIndex = 0
			st.ReasoningPartAdded = false
			st.FuncInitialInput = make(map[int]string)
			st.FuncArgsBuf = make(map[int]*strings.Builder)
			st.FuncNames = make(map[int]string)
			st.FuncCallIDs = make(map[int]string)
			st.FuncCustom = make(map[int]bool)
			st.WebSearchByBlock = make(map[int]*claudeResponsesWebSearchItem)
			st.WebSearchByToolID = make(map[string]*claudeResponsesWebSearchItem)
			st.WebSearchItems = nil
			st.InputTokens = 0
			st.OutputTokens = 0
			st.UsageSeen = false
			if usage := msg.Get("usage"); usage.Exists() {
				if v := usage.Get("input_tokens"); v.Exists() {
					st.InputTokens = v.Int()
					st.UsageSeen = true
				}
				if v := usage.Get("output_tokens"); v.Exists() {
					st.OutputTokens = v.Int()
					st.UsageSeen = true
				}
			}
			// response.created
			created := []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"","object":"response","created_at":0,"status":"in_progress","background":false,"error":null,"output":[]}}`)
			created, _ = sjson.SetBytes(created, "sequence_number", nextSeq())
			created, _ = sjson.SetBytes(created, "response.id", st.ResponseID)
			created, _ = sjson.SetBytes(created, "response.created_at", st.CreatedAt)
			out = append(out, emitEvent("response.created", created))
			// response.in_progress
			inprog := []byte(`{"type":"response.in_progress","sequence_number":0,"response":{"id":"","object":"response","created_at":0,"status":"in_progress"}}`)
			inprog, _ = sjson.SetBytes(inprog, "sequence_number", nextSeq())
			inprog, _ = sjson.SetBytes(inprog, "response.id", st.ResponseID)
			inprog, _ = sjson.SetBytes(inprog, "response.created_at", st.CreatedAt)
			out = append(out, emitEvent("response.in_progress", inprog))
		}
	case "content_block_start":
		cb := root.Get("content_block")
		if !cb.Exists() {
			return out
		}
		idx := int(root.Get("index").Int())
		typ := cb.Get("type").String()
		if typ == "text" {
			// open message item + content part
			st.InTextBlock = true
			st.CurrentTextBuf.Reset()
			st.CurrentMsgID = fmt.Sprintf("msg_%s_0", st.ResponseID)
			item := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"message","status":"in_progress","content":[],"role":"assistant"}}`)
			item, _ = sjson.SetBytes(item, "sequence_number", nextSeq())
			item, _ = sjson.SetBytes(item, "item.id", st.CurrentMsgID)
			out = append(out, emitEvent("response.output_item.added", item))

			part := []byte(`{"type":"response.content_part.added","sequence_number":0,"item_id":"","output_index":0,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"text":""}}`)
			part, _ = sjson.SetBytes(part, "sequence_number", nextSeq())
			part, _ = sjson.SetBytes(part, "item_id", st.CurrentMsgID)
			out = append(out, emitEvent("response.content_part.added", part))
		} else if typ == "tool_use" {
			st.InFuncBlock = true
			st.CurrentFCID = cb.Get("id").String()
			name := cb.Get("name").String()
			_, isCustomTool := customToolNames[name]
			if st.FuncCustom == nil {
				st.FuncCustom = make(map[int]bool)
			}

			if st.FuncInitialInput == nil {
				st.FuncInitialInput = make(map[int]string)
			}
			st.FuncInitialInput[idx] = initialClaudeToolArguments(cb)
			st.FuncCustom[idx] = isCustomTool
			isToolSearch := isToolSearchToolName(requestForToolMetadata, name)
			var item []byte
			if isCustomTool {
				item = []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"custom_tool_call","status":"in_progress","input":"","call_id":"","name":""}}`)
				item, _ = sjson.SetBytes(item, "item.id", fmt.Sprintf("ctc_%s", st.CurrentFCID))
				item, _ = sjson.SetBytes(item, "item.call_id", st.CurrentFCID)
				item, _ = sjson.SetBytes(item, "item.name", name)
			} else {
				item = []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"function_call","status":"in_progress","arguments":"","call_id":"","name":""}}`)
				item, _ = sjson.SetBytes(item, "item.id", fmt.Sprintf("fc_%s", st.CurrentFCID))
				item, _ = sjson.SetBytes(item, "item.call_id", st.CurrentFCID)
				item, _ = sjson.SetBytes(item, "item.name", name)
			}
			// Report the original client-facing tool identity instead of the
			// Claude-safe name Claude echoed back.
			item = applyResponsesFunctionCallNamespaceFields(item, requestForToolMetadata, name, "item")
			item, _ = sjson.SetBytes(item, "sequence_number", nextSeq())
			item, _ = sjson.SetBytes(item, "output_index", idx)
			out = append(out, emitEvent("response.output_item.added", item))
			if st.FuncArgsBuf[idx] == nil {
				st.FuncArgsBuf[idx] = &strings.Builder{}
			}
			// record function metadata for aggregation
			st.FuncCallIDs[idx] = st.CurrentFCID
			st.FuncNames[idx] = name
			if isToolSearch {
				// Replace the ordinary function_call added event with the
				// tool_search_call item; Responses has no argument delta
				// events for it, and Codex dispatches from output_item.done.
				out = out[:len(out)-1]
				st.FuncItemAdded[idx] = true
				out = append(out, toolSearchCallEvent("response.output_item.added", nextSeq(), idx, buildResponsesToolSearchCallItem(st.CurrentFCID, "in_progress", "")))
			}
		} else if typ == "server_tool_use" {
			if name := cb.Get("name").String(); name != claudeWebSearchToolName {
				// Reachability guard: only web_search can be enabled on Claude by
				// this translator, so anything else means a new upstream tool.
				log.Debugf("claude->responses: unmapped server_tool_use %q at block %d", name, idx)
			} else {
				item := st.startWebSearch(idx, cb.Get("id").String())
				added := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"web_search_call","status":"in_progress","action":{"type":"search","query":""}}}`)
				added, _ = sjson.SetBytes(added, "sequence_number", nextSeq())
				added, _ = sjson.SetBytes(added, "output_index", item.OutputIndex)
				added, _ = sjson.SetBytes(added, "item.id", responsesWebSearchCallID(item.ToolUseID))
				out = append(out, emitEvent("response.output_item.added", added))
			}
		} else if typ == "web_search_tool_result" {
			// Unlike text or tool_use blocks, a result block carries its full
			// content up front and has no deltas, so the item is closed here
			// rather than at content_block_stop.
			if item := st.WebSearchByToolID[cb.Get("tool_use_id").String()]; item != nil {
				item.Results = claudeWebSearchResultsToResponses(cb.Get("content"))
				out = append(out, st.finalizeWebSearch(item, nextSeq)...)
			} else {
				log.Debugf("claude->responses: web_search_tool_result without matching server_tool_use at block %d", idx)
			}
		} else if typ == "thinking" || typ == "redacted_thinking" {
			// start reasoning item
			st.ReasoningActive = true
			st.ReasoningIndex = idx
			st.ReasoningBuf.Reset()
			st.ReasoningEnc = claudeReasoningCarrier(cb)
			st.ReasoningItemID = fmt.Sprintf("rs_%s_%d", st.ResponseID, idx)
			item := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"reasoning","status":"in_progress","summary":[]}}`)
			item, _ = sjson.SetBytes(item, "sequence_number", nextSeq())
			item, _ = sjson.SetBytes(item, "output_index", idx)
			item, _ = sjson.SetBytes(item, "item.id", st.ReasoningItemID)
			out = append(out, emitEvent("response.output_item.added", item))
			// add a summary part placeholder
			part := []byte(`{"type":"response.reasoning_summary_part.added","sequence_number":0,"item_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)
			part, _ = sjson.SetBytes(part, "sequence_number", nextSeq())
			part, _ = sjson.SetBytes(part, "item_id", st.ReasoningItemID)
			part, _ = sjson.SetBytes(part, "output_index", idx)
			out = append(out, emitEvent("response.reasoning_summary_part.added", part))
			st.ReasoningPartAdded = true
		}
	case "content_block_delta":
		d := root.Get("delta")
		if !d.Exists() {
			return out
		}
		dt := d.Get("type").String()
		if dt == "text_delta" {
			if t := d.Get("text"); t.Exists() {
				text := st.TextBuffer.Text(t)
				msg := []byte(`{"type":"response.output_text.delta","sequence_number":0,"item_id":"","output_index":0,"content_index":0,"delta":"","logprobs":[]}`)
				msg, _ = sjson.SetBytes(msg, "sequence_number", nextSeq())
				msg, _ = sjson.SetBytes(msg, "item_id", st.CurrentMsgID)
				msg, _ = sjson.SetBytes(msg, "delta", text)
				out = append(out, emitEvent("response.output_text.delta", msg))
				// aggregate text for response.output
				st.TextBuf.WriteString(text)
				st.CurrentTextBuf.WriteString(text)
			}
		} else if dt == "input_json_delta" {
			if item := st.WebSearchByBlock[int(root.Get("index").Int())]; item != nil {
				if pj := d.Get("partial_json"); pj.Exists() {
					item.InputBuf.WriteString(pj.String())
				}
				return [][]byte{}
			}
			idx := int(root.Get("index").Int())
			if pj := d.Get("partial_json"); pj.Exists() {
				if st.FuncArgsBuf[idx] == nil {
					st.FuncArgsBuf[idx] = &strings.Builder{}
				}
				st.FuncArgsBuf[idx].WriteString(pj.String())
				if st.FuncCustom[idx] || st.FuncItemAdded[idx] {
					return [][]byte{}
				}
				msg := []byte(`{"type":"response.function_call_arguments.delta","sequence_number":0,"item_id":"","output_index":0,"delta":""}`)
				msg, _ = sjson.SetBytes(msg, "sequence_number", nextSeq())
				msg, _ = sjson.SetBytes(msg, "item_id", fmt.Sprintf("fc_%s", st.CurrentFCID))
				msg, _ = sjson.SetBytes(msg, "output_index", idx)
				msg, _ = translatorcommon.SetStringWithoutHTMLEscape(msg, "delta", pj.String())
				out = append(out, emitEvent("response.function_call_arguments.delta", msg))
			}
		} else if dt == "thinking_delta" {
			if st.ReasoningActive {
				if t := d.Get("thinking"); t.Exists() {
					text := st.ReasoningBuffer.Text(t)
					st.ReasoningBuf.WriteString(text)
					msg := []byte(`{"type":"response.reasoning_summary_text.delta","sequence_number":0,"item_id":"","output_index":0,"summary_index":0,"delta":""}`)
					msg, _ = sjson.SetBytes(msg, "sequence_number", nextSeq())
					msg, _ = sjson.SetBytes(msg, "item_id", st.ReasoningItemID)
					msg, _ = sjson.SetBytes(msg, "output_index", st.ReasoningIndex)
					msg, _ = sjson.SetBytes(msg, "delta", text)
					out = append(out, emitEvent("response.reasoning_summary_text.delta", msg))
				}
			}
		} else if dt == "signature_delta" {
			if st.ReasoningActive {
				st.ReasoningEnc = d.Get("signature").String()
			}
		}
	case "content_block_stop":
		idx := int(root.Get("index").Int())
		if st.InTextBlock {
			fullText := st.CurrentTextBuf.String()
			done := []byte(`{"type":"response.output_text.done","sequence_number":0,"item_id":"","output_index":0,"content_index":0,"text":"","logprobs":[]}`)
			done, _ = sjson.SetBytes(done, "sequence_number", nextSeq())
			done, _ = sjson.SetBytes(done, "item_id", st.CurrentMsgID)
			done, _ = sjson.SetBytes(done, "text", fullText)
			out = append(out, emitEvent("response.output_text.done", done))
			partDone := []byte(`{"type":"response.content_part.done","sequence_number":0,"item_id":"","output_index":0,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"text":""}}`)
			partDone, _ = sjson.SetBytes(partDone, "sequence_number", nextSeq())
			partDone, _ = sjson.SetBytes(partDone, "item_id", st.CurrentMsgID)
			partDone, _ = sjson.SetBytes(partDone, "part.text", fullText)
			out = append(out, emitEvent("response.content_part.done", partDone))
			final := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{"id":"","type":"message","status":"completed","content":[{"type":"output_text","text":""}],"role":"assistant"}}`)
			final, _ = sjson.SetBytes(final, "sequence_number", nextSeq())
			final, _ = sjson.SetBytes(final, "item.id", st.CurrentMsgID)
			final, _ = sjson.SetBytes(final, "item.content.0.text", fullText)
			out = append(out, emitEvent("response.output_item.done", final))
			st.InTextBlock = false
		} else if st.InFuncBlock {
			args := st.FuncInitialInput[idx]
			if buf := st.FuncArgsBuf[idx]; buf != nil && buf.Len() > 0 {
				args = buf.String()
			}
			if args == "" && !st.FuncCustom[idx] {
				args = "{}"
			}
			if st.FuncItemAdded[idx] {
				// The tool_search_call item replaces the function_call pair.
				status := "completed"
				if stop := root.Get("delta.stop_reason").String(); stop == "max_tokens" || stop == "refusal" {
					status = "incomplete"
				}
				out = append(out, toolSearchCallEvent("response.output_item.done", nextSeq(), idx, buildResponsesToolSearchCallItem(st.CurrentFCID, toolSearchCallStatus(status, args), args)))
				st.InFuncBlock = false
			} else if st.FuncCustom[idx] {
				input := unwrapCustomToolInput(args)
				inputDone := []byte(`{"type":"response.custom_tool_call_input.done","sequence_number":0,"item_id":"","output_index":0,"input":""}`)
				inputDone, _ = sjson.SetBytes(inputDone, "sequence_number", nextSeq())
				inputDone, _ = sjson.SetBytes(inputDone, "item_id", fmt.Sprintf("ctc_%s", st.CurrentFCID))
				inputDone, _ = sjson.SetBytes(inputDone, "output_index", idx)
				inputDone, _ = sjson.SetBytes(inputDone, "input", input)
				out = append(out, emitEvent("response.custom_tool_call_input.done", inputDone))

				itemDone := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{"id":"","type":"custom_tool_call","status":"completed","input":"","call_id":"","name":""}}`)
				itemDone, _ = sjson.SetBytes(itemDone, "sequence_number", nextSeq())
				itemDone, _ = sjson.SetBytes(itemDone, "output_index", idx)
				itemDone, _ = sjson.SetBytes(itemDone, "item.id", fmt.Sprintf("ctc_%s", st.CurrentFCID))
				itemDone, _ = sjson.SetBytes(itemDone, "item.input", input)
				itemDone, _ = sjson.SetBytes(itemDone, "item.call_id", st.CurrentFCID)
				itemDone = applyResponsesFunctionCallNamespaceFields(itemDone, requestForToolMetadata, st.FuncNames[idx], "item")
				out = append(out, emitEvent("response.output_item.done", itemDone))
			} else {
				fcDone := []byte(`{"type":"response.function_call_arguments.done","sequence_number":0,"item_id":"","output_index":0,"arguments":""}`)
				fcDone, _ = sjson.SetBytes(fcDone, "sequence_number", nextSeq())
				fcDone, _ = sjson.SetBytes(fcDone, "item_id", fmt.Sprintf("fc_%s", st.CurrentFCID))
				fcDone, _ = sjson.SetBytes(fcDone, "output_index", idx)
				fcDone, _ = translatorcommon.SetStringWithoutHTMLEscape(fcDone, "arguments", args)
				out = append(out, emitEvent("response.function_call_arguments.done", fcDone))
				itemDone := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{"id":"","type":"function_call","status":"completed","arguments":"","call_id":"","name":""}}`)
				itemDone, _ = sjson.SetBytes(itemDone, "sequence_number", nextSeq())
				itemDone, _ = sjson.SetBytes(itemDone, "output_index", idx)
				itemDone, _ = sjson.SetBytes(itemDone, "item.id", fmt.Sprintf("fc_%s", st.CurrentFCID))
				itemDone, _ = translatorcommon.SetStringWithoutHTMLEscape(itemDone, "item.arguments", args)
				itemDone, _ = sjson.SetBytes(itemDone, "item.call_id", st.CurrentFCID)
				itemDone = applyResponsesFunctionCallNamespaceFields(itemDone, requestForToolMetadata, st.FuncNames[idx], "item")
				out = append(out, emitEvent("response.output_item.done", itemDone))
			}
			st.InFuncBlock = false
		} else if st.ReasoningActive {
			full := st.ReasoningBuf.String()
			textDone := []byte(`{"type":"response.reasoning_summary_text.done","sequence_number":0,"item_id":"","output_index":0,"summary_index":0,"text":""}`)
			textDone, _ = sjson.SetBytes(textDone, "sequence_number", nextSeq())
			textDone, _ = sjson.SetBytes(textDone, "item_id", st.ReasoningItemID)
			textDone, _ = sjson.SetBytes(textDone, "output_index", st.ReasoningIndex)
			textDone, _ = sjson.SetBytes(textDone, "text", full)
			out = append(out, emitEvent("response.reasoning_summary_text.done", textDone))
			partDone := []byte(`{"type":"response.reasoning_summary_part.done","sequence_number":0,"item_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)
			partDone, _ = sjson.SetBytes(partDone, "sequence_number", nextSeq())
			partDone, _ = sjson.SetBytes(partDone, "item_id", st.ReasoningItemID)
			partDone, _ = sjson.SetBytes(partDone, "output_index", st.ReasoningIndex)
			partDone, _ = sjson.SetBytes(partDone, "part.text", full)
			out = append(out, emitEvent("response.reasoning_summary_part.done", partDone))
			itemDone := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{"id":"","type":"reasoning","status":"completed","encrypted_content":"","summary":[{"type":"summary_text","text":""}]}}`)
			itemDone, _ = sjson.SetBytes(itemDone, "sequence_number", nextSeq())
			itemDone, _ = sjson.SetBytes(itemDone, "output_index", st.ReasoningIndex)
			itemDone, _ = sjson.SetBytes(itemDone, "item.id", st.ReasoningItemID)
			itemDone, _ = sjson.SetBytes(itemDone, "item.summary.0.text", full)
			itemDone, _ = sjson.SetBytes(itemDone, "item.encrypted_content", st.ReasoningEnc)
			out = append(out, emitEvent("response.output_item.done", itemDone))
			st.ReasoningActive = false
			st.ReasoningPartAdded = false
		}
	case "message_delta":
		if usage := root.Get("usage"); usage.Exists() {
			if v := usage.Get("output_tokens"); v.Exists() {
				st.OutputTokens = v.Int()
				st.UsageSeen = true
			}
			if v := usage.Get("input_tokens"); v.Exists() {
				st.InputTokens = v.Int()
				st.UsageSeen = true
			}
		}
		if reason := root.Get("delta.stop_reason"); reason.Exists() {
			st.StopReason = reason.String()
		}
	case "message_stop":
		// Close any web search items whose result block never arrived; the client
		// must not be left with a dangling in_progress item.
		for _, item := range st.WebSearchItems {
			out = append(out, st.finalizeWebSearch(item, nextSeq)...)
		}

		completed := []byte(`{"type":"response.completed","sequence_number":0,"response":{"id":"","object":"response","created_at":0,"status":"completed","background":false,"error":null}}`)
		completed, _ = sjson.SetBytes(completed, "sequence_number", nextSeq())
		completed, _ = sjson.SetBytes(completed, "response.id", st.ResponseID)
		completed, _ = sjson.SetBytes(completed, "response.created_at", st.CreatedAt)
		// A max_tokens stop reason means the turn was truncated, and pause_turn
		// means a server-tool iteration is unfinished: report an incomplete
		// response so clients can distinguish it from a full answer.
		switch strings.ToLower(strings.TrimSpace(st.StopReason)) {
		case "max_tokens", "model_context_window_exceeded":
			// A filled context window is a truncation, not a request fault: keep
			// the generated output, tool calls, and usage as incomplete output.
			completed, _ = sjson.SetBytes(completed, "response.status", "incomplete")
			completed, _ = sjson.SetBytes(completed, "response.incomplete_details.reason", "max_output_tokens")
		case "refusal":
			// Safety classifiers stop the turn with a normal 200. Responses clients
			// treat content_filter as a retryable refusal instead of a finished answer.
			completed, _ = sjson.SetBytes(completed, "response.status", "incomplete")
			completed, _ = sjson.SetBytes(completed, "response.incomplete_details.reason", "content_filter")
		case "pause_turn":
			// Anthropic's server-tool iteration pause is unfinished, not a token limit:
			// https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons#pause_turn
			// Responses has no matching incomplete reason, so keep its nullable details null.
			completed, _ = sjson.SetBytes(completed, "response.status", "incomplete")
			completed, _ = sjson.SetBytes(completed, "response.incomplete_details", nil)
			completed, _ = sjson.SetBytes(completed, "response.end_turn", false)
		}
		// Inject original request fields into response as per docs/response.completed.json

		reqBytes := pickRequestJSON(originalRequestRawJSON, requestRawJSON)
		if len(reqBytes) > 0 {
			req := gjson.ParseBytes(reqBytes)
			if v := req.Get("instructions"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.instructions", v.String())
			}
			if v := req.Get("max_output_tokens"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.max_output_tokens", v.Int())
			}
			if v := req.Get("max_tool_calls"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.max_tool_calls", v.Int())
			}
			if v := req.Get("model"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.model", v.String())
			}
			if v := req.Get("parallel_tool_calls"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.parallel_tool_calls", v.Bool())
			}
			if v := req.Get("previous_response_id"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.previous_response_id", v.String())
			}
			if v := req.Get("prompt_cache_key"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.prompt_cache_key", v.String())
			}
			if v := req.Get("reasoning"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.reasoning", v.Value())
			}
			if v := req.Get("safety_identifier"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.safety_identifier", v.String())
			}
			if v := req.Get("service_tier"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.service_tier", v.String())
			}
			if v := req.Get("store"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.store", v.Bool())
			}
			if v := req.Get("temperature"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.temperature", v.Float())
			}
			if v := req.Get("text"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.text", v.Value())
			}
			if v := req.Get("tool_choice"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.tool_choice", v.Value())
			}
			if v := req.Get("tools"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.tools", v.Value())
			}
			if v := req.Get("top_logprobs"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.top_logprobs", v.Int())
			}
			if v := req.Get("top_p"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.top_p", v.Float())
			}
			if v := req.Get("truncation"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.truncation", v.String())
			}
			if v := req.Get("user"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.user", v.Value())
			}
			if v := req.Get("metadata"); v.Exists() {
				completed, _ = sjson.SetBytes(completed, "response.metadata", v.Value())
			}
		}

		// Build response.output from aggregated state
		outputsWrapper := []byte(`{"arr":[]}`)
		// reasoning item (if any). A redacted_thinking block carries no text, so
		// the carrier (signature or redacted marker) alone is enough to include it.
		if st.ReasoningBuf.Len() > 0 || st.ReasoningPartAdded || st.ReasoningEnc != "" {
			item := []byte(`{"id":"","type":"reasoning","encrypted_content":"","summary":[{"type":"summary_text","text":""}]}`)
			item, _ = sjson.SetBytes(item, "id", st.ReasoningItemID)
			item, _ = sjson.SetBytes(item, "encrypted_content", st.ReasoningEnc)
			item, _ = sjson.SetBytes(item, "summary.0.text", st.ReasoningBuf.String())
			outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
		}
		// assistant message item (if any text)
		if st.TextBuf.Len() > 0 || st.InTextBlock || st.CurrentMsgID != "" {
			item := []byte(`{"id":"","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":""}],"role":"assistant"}`)
			item, _ = sjson.SetBytes(item, "id", st.CurrentMsgID)
			item, _ = sjson.SetBytes(item, "content.0.text", st.TextBuf.String())
			outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
		}
		// web_search_call and function/custom_tool_call items, interleaved by
		// Claude content-block index to match the non-stream aggregation order.
		idxSet := make(map[int]bool, len(st.FuncArgsBuf)+len(st.WebSearchByBlock))
		for idx := range st.FuncArgsBuf {
			idxSet[idx] = true
		}
		for idx := range st.WebSearchByBlock {
			idxSet[idx] = true
		}
		if len(idxSet) > 0 {
			// collect indices
			idxs := make([]int, 0, len(idxSet))
			for idx := range idxSet {
				idxs = append(idxs, idx)
			}
			// simple sort (small N), avoid adding new imports
			for i := 0; i < len(idxs); i++ {
				for j := i + 1; j < len(idxs); j++ {
					if idxs[j] < idxs[i] {
						idxs[i], idxs[j] = idxs[j], idxs[i]
					}
				}
			}
			for _, idx := range idxs {
				if ws := st.WebSearchByBlock[idx]; ws != nil {
					outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", ws.render())
					continue
				}
				args := ""
				if b := st.FuncArgsBuf[idx]; b != nil {
					args = b.String()
				}
				if args == "" {
					args = st.FuncInitialInput[idx]
				}
				callID := st.FuncCallIDs[idx]
				name := st.FuncNames[idx]
				if callID == "" && st.CurrentFCID != "" {
					callID = st.CurrentFCID
				}
				if st.FuncCustom[idx] {
					item := []byte(`{"id":"","type":"custom_tool_call","status":"completed","input":"","call_id":"","name":""}`)
					item, _ = sjson.SetBytes(item, "id", fmt.Sprintf("ctc_%s", callID))
					item, _ = sjson.SetBytes(item, "input", unwrapCustomToolInput(args))
					item, _ = sjson.SetBytes(item, "call_id", callID)
					item, _ = sjson.SetBytes(item, "name", name)
					item = applyResponsesFunctionCallNamespaceFields(item, reqBytes, name, "")
					outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
				} else {
					item := []byte(`{"id":"","type":"function_call","status":"completed","arguments":"","call_id":"","name":""}`)
					item, _ = sjson.SetBytes(item, "id", fmt.Sprintf("fc_%s", callID))
					item, _ = translatorcommon.SetStringWithoutHTMLEscape(item, "arguments", args)
					item, _ = sjson.SetBytes(item, "call_id", callID)
					item, _ = sjson.SetBytes(item, "name", name)
					item = applyResponsesFunctionCallNamespaceFields(item, reqBytes, name, "")
					outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
				}
			}
		}
		if gjson.GetBytes(outputsWrapper, "arr.#").Int() > 0 {
			completed, _ = sjson.SetRawBytes(completed, "response.output", []byte(gjson.GetBytes(outputsWrapper, "arr").Raw))
		}

		reasoningTokens := int64(0)
		if st.ReasoningBuf.Len() > 0 {
			reasoningTokens = int64(st.ReasoningBuf.Len() / 4)
		}
		usagePresent := st.UsageSeen || reasoningTokens > 0
		if usagePresent {
			completed, _ = sjson.SetBytes(completed, "response.usage.input_tokens", st.InputTokens)
			completed, _ = sjson.SetBytes(completed, "response.usage.input_tokens_details.cached_tokens", 0)
			completed, _ = sjson.SetBytes(completed, "response.usage.output_tokens", st.OutputTokens)
			completed, _ = sjson.SetBytes(completed, "response.usage.output_tokens_details.reasoning_tokens", reasoningTokens)
			total := st.InputTokens + st.OutputTokens
			if total > 0 || st.UsageSeen {
				completed, _ = sjson.SetBytes(completed, "response.usage.total_tokens", total)
			}
		}
		out = append(out, emitEvent("response.completed", completed))
	}

	return out
}

// ConvertClaudeResponseToOpenAIResponsesNonStream aggregates Claude SSE into a single OpenAI Responses JSON.
func ConvertClaudeResponseToOpenAIResponsesNonStream(_ context.Context, _ string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	rawJSON, nativeModel := translatorcommon.ClaudeMessagesJSONToSSE(rawJSON)
	// Aggregate Claude SSE lines into a single OpenAI Responses JSON (non-stream)
	// We follow the same aggregation logic as the streaming variant but produce
	// one final object matching docs/out.json structure.

	// Collect SSE data: lines start with "data: "; ignore others
	var chunks [][]byte
	{
		// Use a simple scanner to iterate through raw bytes
		// Note: extremely large responses may require increasing the buffer
		scanner := bufio.NewScanner(bytes.NewReader(rawJSON))
		buf := make([]byte, 52_428_800) // 50MB
		scanner.Buffer(buf, 52_428_800)
		for scanner.Scan() {
			line := scanner.Bytes()
			if !bytes.HasPrefix(line, dataTag) {
				continue
			}
			chunks = append(chunks, line[len(dataTag):])
		}
	}

	// Base OpenAI Responses (non-stream) object
	out := []byte(`{"id":"","object":"response","created_at":0,"status":"completed","background":false,"error":null,"incomplete_details":null,"output":[],"usage":{"input_tokens":0,"input_tokens_details":{"cached_tokens":0},"output_tokens":0,"output_tokens_details":{},"total_tokens":0}}`)

	// Aggregation state
	var (
		responseID      string
		createdAt       int64
		currentMsgID    string
		currentFCID     string
		textBuf         strings.Builder
		reasoningBuf    strings.Builder
		reasoningActive bool
		reasoningEnc    string
		reasoningItemID string
		inputTokens     int64
		outputTokens    int64
		stopReason      string
	)

	// Per-index tool call aggregation
	type toolState struct {
		initialInput string
		id           string
		name         string
		args         strings.Builder
		itemType     string
		results      []byte
	}
	toolCalls := make(map[int]*toolState)
	webSearchByToolID := make(map[string]*toolState)

	// Walk through SSE chunks to fill state
	for _, ch := range chunks {
		root := gjson.ParseBytes(ch)
		ev := root.Get("type").String()

		switch ev {
		case "message_start":
			if msg := root.Get("message"); msg.Exists() {
				responseID = msg.Get("id").String()
				createdAt = time.Now().Unix()
				if usage := msg.Get("usage"); usage.Exists() {
					inputTokens = usage.Get("input_tokens").Int()
				}
			}

		case "content_block_start":
			cb := root.Get("content_block")
			if !cb.Exists() {
				continue
			}
			idx := int(root.Get("index").Int())
			typ := cb.Get("type").String()
			switch typ {
			case "text":
				currentMsgID = "msg_" + responseID + "_0"
			case "tool_use":
				currentFCID = cb.Get("id").String()
				name := cb.Get("name").String()
				if toolCalls[idx] == nil {
					toolCalls[idx] = &toolState{id: currentFCID, name: name}
				} else {
					toolCalls[idx].id = currentFCID
					toolCalls[idx].name = name
				}
				toolCalls[idx].initialInput = initialClaudeToolArguments(cb)
			case "server_tool_use":
				name := cb.Get("name").String()
				if name != claudeWebSearchToolName {
					log.Debugf("claude->responses: unmapped server_tool_use %q at block %d", name, idx)
					continue
				}
				toolUseID := cb.Get("id").String()
				state := &toolState{id: toolUseID, name: name, itemType: "web_search_call"}
				toolCalls[idx] = state
				webSearchByToolID[toolUseID] = state
				if input := cb.Get("input"); input.IsObject() && claudeWebSearchQuery(input.Raw) != "" {
					state.args.WriteString(input.Raw)
				}
			case "web_search_tool_result":
				toolUseID := cb.Get("tool_use_id").String()
				if state := webSearchByToolID[toolUseID]; state != nil {
					state.results = claudeWebSearchResultsToResponses(cb.Get("content"))
				} else if toolUseID != "" {
					// Continuation after pause_turn: the search started in the
					// previous response; keep its result under the same id.
					state := &toolState{id: toolUseID, itemType: "web_search_call"}
					state.results = claudeWebSearchResultsToResponses(cb.Get("content"))
					toolCalls[idx] = state
					webSearchByToolID[toolUseID] = state
				} else {
					log.Debugf("claude->responses: web_search_tool_result without matching server_tool_use at block %d", idx)
				}
			case "thinking", "redacted_thinking":
				reasoningActive = true
				reasoningItemID = fmt.Sprintf("rs_%s_%d", responseID, idx)
				reasoningEnc = claudeReasoningCarrier(cb)
			}

		case "content_block_delta":
			d := root.Get("delta")
			if !d.Exists() {
				continue
			}
			dt := d.Get("type").String()
			switch dt {
			case "text_delta":
				if t := d.Get("text"); t.Exists() {
					textBuf.WriteString(t.String())
				}
			case "input_json_delta":
				if pj := d.Get("partial_json"); pj.Exists() {
					idx := int(root.Get("index").Int())
					if toolCalls[idx] == nil {
						toolCalls[idx] = &toolState{}
					}
					toolCalls[idx].args.WriteString(pj.String())
				}
			case "thinking_delta":
				if reasoningActive {
					if t := d.Get("thinking"); t.Exists() {
						reasoningBuf.WriteString(t.String())
					}
				}
			case "signature_delta":
				if reasoningActive {
					reasoningEnc = d.Get("signature").String()
				}
			}

		case "content_block_stop":
			// Nothing special to finalize for non-stream aggregation
			_ = root

		case "message_delta":
			if usage := root.Get("usage"); usage.Exists() {
				outputTokens = usage.Get("output_tokens").Int()
			}
			if reason := root.Get("delta.stop_reason"); reason.Exists() {
				stopReason = reason.String()
			}
		}
	}

	// Populate base fields
	out, _ = sjson.SetBytes(out, "id", responseID)
	out, _ = sjson.SetBytes(out, "created_at", createdAt)
	// A max_tokens stop reason means the turn was truncated, and pause_turn
	// means a server-tool iteration is unfinished: report an incomplete
	// response so clients can distinguish it from a full answer.
	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "max_tokens", "model_context_window_exceeded":
		// A filled context window is a truncation, not a request fault: keep
		// the generated output, tool calls, and usage as incomplete output.
		out, _ = sjson.SetBytes(out, "status", "incomplete")
		out, _ = sjson.SetBytes(out, "incomplete_details.reason", "max_output_tokens")
	case "refusal":
		// Safety classifiers stop the turn with a normal 200. Responses clients
		// treat content_filter as a retryable refusal instead of a finished answer.
		out, _ = sjson.SetBytes(out, "status", "incomplete")
		out, _ = sjson.SetBytes(out, "incomplete_details.reason", "content_filter")
	case "pause_turn":
		// Anthropic's server-tool iteration pause is unfinished, not a token limit:
		// https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons#pause_turn
		// Responses has no matching incomplete reason, so keep its nullable details null.
		out, _ = sjson.SetBytes(out, "status", "incomplete")
		out, _ = sjson.SetBytes(out, "incomplete_details", nil)
		out, _ = sjson.SetBytes(out, "end_turn", false)
	}

	// Inject request echo fields as top-level (similar to streaming variant)
	reqBytes := pickRequestJSON(originalRequestRawJSON, requestRawJSON)
	customToolNames := responsesCustomToolNames(reqBytes)
	if len(reqBytes) > 0 {
		req := gjson.ParseBytes(reqBytes)
		if v := req.Get("instructions"); v.Exists() {
			out, _ = sjson.SetBytes(out, "instructions", v.String())
		}
		if v := req.Get("max_output_tokens"); v.Exists() {
			out, _ = sjson.SetBytes(out, "max_output_tokens", v.Int())
		}
		if v := req.Get("max_tool_calls"); v.Exists() {
			out, _ = sjson.SetBytes(out, "max_tool_calls", v.Int())
		}
		if v := req.Get("model"); v.Exists() {
			out, _ = sjson.SetBytes(out, "model", v.String())
		}
		if v := req.Get("parallel_tool_calls"); v.Exists() {
			out, _ = sjson.SetBytes(out, "parallel_tool_calls", v.Bool())
		}
		if v := req.Get("previous_response_id"); v.Exists() {
			out, _ = sjson.SetBytes(out, "previous_response_id", v.String())
		}
		if v := req.Get("prompt_cache_key"); v.Exists() {
			out, _ = sjson.SetBytes(out, "prompt_cache_key", v.String())
		}
		if v := req.Get("reasoning"); v.Exists() {
			out, _ = sjson.SetBytes(out, "reasoning", v.Value())
		}
		if v := req.Get("safety_identifier"); v.Exists() {
			out, _ = sjson.SetBytes(out, "safety_identifier", v.String())
		}
		if v := req.Get("service_tier"); v.Exists() {
			out, _ = sjson.SetBytes(out, "service_tier", v.String())
		}
		if v := req.Get("store"); v.Exists() {
			out, _ = sjson.SetBytes(out, "store", v.Bool())
		}
		if v := req.Get("temperature"); v.Exists() {
			out, _ = sjson.SetBytes(out, "temperature", v.Float())
		}
		if v := req.Get("text"); v.Exists() {
			out, _ = sjson.SetBytes(out, "text", v.Value())
		}
		if v := req.Get("tool_choice"); v.Exists() {
			out, _ = sjson.SetBytes(out, "tool_choice", v.Value())
		}
		if v := req.Get("tools"); v.Exists() {
			out, _ = sjson.SetBytes(out, "tools", v.Value())
		}
		if v := req.Get("top_logprobs"); v.Exists() {
			out, _ = sjson.SetBytes(out, "top_logprobs", v.Int())
		}
		if v := req.Get("top_p"); v.Exists() {
			out, _ = sjson.SetBytes(out, "top_p", v.Float())
		}
		if v := req.Get("truncation"); v.Exists() {
			out, _ = sjson.SetBytes(out, "truncation", v.String())
		}
		if v := req.Get("user"); v.Exists() {
			out, _ = sjson.SetBytes(out, "user", v.Value())
		}
		if v := req.Get("metadata"); v.Exists() {
			out, _ = sjson.SetBytes(out, "metadata", v.Value())
		}
	}

	// A native response's model is authoritative; otherwise retain request echo
	// behavior, including the existing SSE path.
	if nativeModel != "" {
		out, _ = sjson.SetBytes(out, "model", nativeModel)
	}

	// Build output array
	outputsWrapper := []byte(`{"arr":[]}`)
	if reasoningBuf.Len() > 0 || reasoningEnc != "" {
		item := []byte(`{"id":"","type":"reasoning","encrypted_content":"","summary":[{"type":"summary_text","text":""}]}`)
		item, _ = sjson.SetBytes(item, "id", reasoningItemID)
		item, _ = sjson.SetBytes(item, "encrypted_content", reasoningEnc)
		item, _ = sjson.SetBytes(item, "summary.0.text", reasoningBuf.String())
		outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
	}
	if currentMsgID != "" || textBuf.Len() > 0 {
		item := []byte(`{"id":"","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":""}],"role":"assistant"}`)
		item, _ = sjson.SetBytes(item, "id", currentMsgID)
		item, _ = sjson.SetBytes(item, "content.0.text", textBuf.String())
		outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
	}
	if len(toolCalls) > 0 {
		// Preserve index order
		idxs := make([]int, 0, len(toolCalls))
		for i := range toolCalls {
			idxs = append(idxs, i)
		}
		for i := 0; i < len(idxs); i++ {
			for j := i + 1; j < len(idxs); j++ {
				if idxs[j] < idxs[i] {
					idxs[i], idxs[j] = idxs[j], idxs[i]
				}
			}
		}
		for _, i := range idxs {
			st := toolCalls[i]
			if st.itemType == "web_search_call" {
				item := buildResponsesWebSearchCallItem(st.id, claudeWebSearchQuery(st.args.String()), st.results)
				// A paused search that never received its result stays in_progress
				// so the next request can send it back without a result.
				if strings.EqualFold(strings.TrimSpace(stopReason), "pause_turn") && len(st.results) == 0 {
					item, _ = sjson.SetBytes(item, "status", "in_progress")
				}
				outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
				continue
			}
			args := st.args.String()
			if args == "" {
				args = st.initialInput
			}
			_, isCustom := customToolNames[st.name]
			if !isCustom && args == "" {
				args = "{}"
			}
			if isCustom {
				item := []byte(`{"id":"","type":"custom_tool_call","status":"completed","input":"","call_id":"","name":""}`)
				item, _ = sjson.SetBytes(item, "id", fmt.Sprintf("ctc_%s", st.id))
				item, _ = sjson.SetBytes(item, "input", unwrapCustomToolInput(args))
				item, _ = sjson.SetBytes(item, "call_id", st.id)
				item, _ = sjson.SetBytes(item, "name", st.name)
				item = applyResponsesFunctionCallNamespaceFields(item, reqBytes, st.name, "")
				outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
			} else {
				item := []byte(`{"id":"","type":"function_call","status":"completed","arguments":"","call_id":"","name":""}`)
				item, _ = sjson.SetBytes(item, "id", fmt.Sprintf("fc_%s", st.id))
				item, _ = sjson.SetBytes(item, "arguments", args)
				item, _ = sjson.SetBytes(item, "call_id", st.id)
				item, _ = sjson.SetBytes(item, "name", st.name)
				item = applyResponsesFunctionCallNamespaceFields(item, reqBytes, st.name, "")
				outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
			}
		}
	}
	if gjson.GetBytes(outputsWrapper, "arr.#").Int() > 0 {
		out, _ = sjson.SetRawBytes(out, "output", []byte(gjson.GetBytes(outputsWrapper, "arr").Raw))
	}

	// Usage
	total := inputTokens + outputTokens
	out, _ = sjson.SetBytes(out, "usage.input_tokens", inputTokens)
	out, _ = sjson.SetBytes(out, "usage.output_tokens", outputTokens)
	out, _ = sjson.SetBytes(out, "usage.total_tokens", total)
	if reasoningBuf.Len() > 0 {
		// Rough estimate similar to chat completions
		reasoningTokens := int64(len(reasoningBuf.String()) / 4)
		if reasoningTokens > 0 {
			out, _ = sjson.SetBytes(out, "usage.output_tokens_details.reasoning_tokens", reasoningTokens)
		}
	}

	return out
}

// The upstream may supply complete arguments in the start event instead of deltas.
// An empty object is a placeholder, not the contents of a custom tool call.
func initialClaudeToolArguments(block gjson.Result) string {
	input := block.Get("input")
	if !input.IsObject() || len(input.Map()) == 0 {
		return ""
	}
	return input.Raw
}
