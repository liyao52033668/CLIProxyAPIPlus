// Package openai provides HTTP handlers for OpenAIResponses API endpoints.
// This package implements the OpenAIResponses-compatible API interface, including model listing
// and chat completion functionality. It supports both streaming and non-streaming responses,
// and manages a pool of clients to interact with backend services.
// The handlers translate OpenAIResponses API requests to the appropriate backend format and
// convert responses back to OpenAIResponses-compatible format.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	. "github.com/router-for-me/CLIProxyAPI/v7/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/common"
	responsesconverter "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/openai/openai/responses"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func writeResponsesSSEChunk(w io.Writer, chunk []byte) {
	if w == nil || len(chunk) == 0 {
		return
	}
	if _, err := w.Write(chunk); err != nil {
		return
	}
	if bytes.HasSuffix(chunk, []byte("\n\n")) || bytes.HasSuffix(chunk, []byte("\r\n\r\n")) {
		return
	}
	suffix := []byte("\n\n")
	if bytes.HasSuffix(chunk, []byte("\r\n")) {
		suffix = []byte("\r\n")
	} else if bytes.HasSuffix(chunk, []byte("\n")) {
		suffix = []byte("\n")
	}
	if _, err := w.Write(suffix); err != nil {
		return
	}
}

type responsesSSEFramer struct {
	pending              []byte
	nextFramePrefix      []byte
	nextFieldSuffix      []byte
	syntheticBreaks      []int
	outputItems          map[int][]byte
	outputOrder          []int
	unindexedOutputItems [][]byte
	isCodexClient        bool
}

func (f *responsesSSEFramer) WriteChunk(w io.Writer, chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	if len(f.nextFieldSuffix) > 0 {
		trimmed := bytes.TrimLeft(chunk, " \t\r\n")
		_, complete, _ := responsesSSEChunkField(trimmed)
		lastLine := bytes.TrimSpace(f.nextFramePrefix[bytes.LastIndexByte(f.nextFramePrefix, '\n')+1:])
		if complete && len(lastLine) > 0 && !bytes.HasPrefix(lastLine, []byte("data:")) {
			f.nextFramePrefix = append(f.nextFramePrefix, f.nextFieldSuffix...)
			f.nextFieldSuffix = nil
		} else {
			f.nextFieldSuffix = append(f.nextFieldSuffix, chunk...)
			trimmed = bytes.TrimLeft(f.nextFieldSuffix, " \t\r\n")
			_, _, partial := responsesSSEChunkField(trimmed)
			if partial {
				return
			}
			chunk = f.nextFieldSuffix
			f.nextFieldSuffix = nil
		}
	}
	if len(f.nextFramePrefix) > 0 {
		payload, found := responsesSSEDataPayload(f.nextFramePrefix)
		if found && json.Valid(payload) && gjson.GetBytes(payload, "type").String() == "" &&
			!responsesSSEHasField(f.nextFramePrefix, []byte("event:")) && responsesSSEFrameLen(f.nextFramePrefix) == 0 {
			trimmed := bytes.TrimLeft(chunk, " \t\r\n")
			field, complete, partial := responsesSSEChunkField(trimmed)
			lastLine := bytes.TrimSpace(f.nextFramePrefix[bytes.LastIndexByte(f.nextFramePrefix, '\n')+1:])
			_, _, lastPartial := responsesSSEChunkField(lastLine)
			if complete && lastPartial {
				joined := append(bytes.Clone(lastLine), trimmed...)
				joinedField, joinedComplete, _ := responsesSSEChunkField(joined)
				if joinedComplete && (joinedField == "event" || joinedField == "data" || joinedField == "id" || joinedField == "retry" ||
					(field != "" && field != "event" && field != "data" && field != "id" && field != "retry")) {
					complete = false
				}
			}
			newFieldPrefix := bytes.HasPrefix(lastLine, []byte("data:"))
			for _, prefix := range [][]byte{[]byte("event:"), []byte("data:"), []byte("id:"), []byte("retry:")} {
				newFieldPrefix = newFieldPrefix || (len(trimmed) < len(prefix) && bytes.HasPrefix(prefix, trimmed))
			}
			if partial && newFieldPrefix {
				f.nextFieldSuffix = append(f.nextFieldSuffix, chunk...)
				return
			}
			if complete && !bytes.HasSuffix(f.nextFramePrefix, []byte("\n")) && !bytes.HasSuffix(f.nextFramePrefix, []byte("\r")) &&
				chunk[0] != '\n' && chunk[0] != '\r' {
				f.nextFramePrefix = append(f.nextFramePrefix, '\n')
			}
		}
		f.nextFramePrefix = append(f.nextFramePrefix, chunk...)
		chunk = f.nextFramePrefix
		f.nextFramePrefix = nil
	}
	if responsesSSEHasEmptyEventData(f.pending) {
		trimmed := bytes.TrimLeft(chunk, " \t\r\n")
		field, complete, partial := responsesSSEChunkField(trimmed)
		if partial {
			f.nextFramePrefix = append(f.nextFramePrefix, chunk...)
			return
		}
		newFrame := complete && field != "data"
		if complete && field == "data" {
			payload, _ := responsesSSEDataPayload(trimmed)
			valid := json.Valid(payload)
			if !valid && !bytes.Equal(payload, []byte("[DONE]")) && responsesSSEFrameLen(trimmed) == 0 {
				f.nextFramePrefix = append(f.nextFramePrefix, chunk...)
				return
			}
			hasEvent := responsesSSEHasField(trimmed, []byte("event:"))
			if valid && hasEvent && responsesSSEEventName(trimmed) == "" && responsesSSEFrameLen(trimmed) == 0 {
				f.nextFramePrefix = append(f.nextFramePrefix, chunk...)
				return
			}
			newFrame = bytes.Equal(payload, []byte("[DONE]")) ||
				(valid && (gjson.GetBytes(payload, "type").String() != "" || hasEvent))
			if valid && !newFrame && responsesSSEFrameLen(trimmed) == 0 {
				f.nextFramePrefix = append(f.nextFramePrefix, chunk...)
				return
			}
		}
		if newFrame {
			f.writeFrame(w, f.pending)
			f.pending = f.pending[:0]
			f.syntheticBreaks = f.syntheticBreaks[:0]
		}
	}
	if responsesSSEStartsNewDataFrame(f.pending, chunk) {
		f.writeFrame(w, f.pending)
		f.pending = f.pending[:0]
		f.syntheticBreaks = f.syntheticBreaks[:0]
	}
	f.pending = responsesSSEAppendChunk(f.pending, &f.syntheticBreaks, chunk)
	for {
		frameLen := responsesSSEFrameLen(f.pending)
		if frameLen == 0 {
			break
		}
		f.writeFrame(w, f.pending[:frameLen])
		copy(f.pending, f.pending[frameLen:])
		f.pending = f.pending[:len(f.pending)-frameLen]
		f.syntheticBreaks = responsesSSEConsumeBreaks(f.syntheticBreaks, frameLen)
	}
	if len(bytes.TrimSpace(f.pending)) == 0 {
		f.pending = f.pending[:0]
		f.syntheticBreaks = f.syntheticBreaks[:0]
		return
	}
	if len(f.pending) == 0 || responsesSSEHasEmptyEventData(f.pending) || !responsesSSECanEmitWithoutDelimiter(f.pending) {
		return
	}
	f.writeFrame(w, f.pending)
	f.pending = f.pending[:0]
	f.syntheticBreaks = f.syntheticBreaks[:0]
}

func (f *responsesSSEFramer) Flush(w io.Writer) {
	if len(f.nextFieldSuffix) > 0 {
		if responsesSSENeedsLineBreak(f.nextFramePrefix, f.nextFieldSuffix) {
			f.nextFramePrefix = append(f.nextFramePrefix, '\n')
		}
		f.nextFramePrefix = append(f.nextFramePrefix, f.nextFieldSuffix...)
		f.nextFieldSuffix = nil
	}
	if len(f.nextFramePrefix) > 0 {
		trimmed := bytes.TrimLeft(f.nextFramePrefix, " \t\r\n")
		_, _, partial := responsesSSEChunkField(trimmed)
		if partial && !bytes.HasPrefix([]byte("data"), trimmed) {
			f.writeFrame(w, f.pending)
			f.pending = f.pending[:0]
			f.syntheticBreaks = f.syntheticBreaks[:0]
		}
		f.pending = responsesSSEAppendChunk(f.pending, &f.syntheticBreaks, f.nextFramePrefix)
		f.nextFramePrefix = nil
	}
	if len(f.pending) == 0 {
		return
	}
	if len(bytes.TrimSpace(f.pending)) == 0 {
		f.pending = f.pending[:0]
		return
	}
	frame := responsesSSERecoverJSONFrame(f.pending, f.syntheticBreaks)
	if !responsesSSECanEmitWithoutDelimiter(frame) {
		f.pending = f.pending[:0]
		return
	}
	f.writeFrame(w, frame)
	f.pending = f.pending[:0]
	f.syntheticBreaks = f.syntheticBreaks[:0]
}

func (f *responsesSSEFramer) writeFrame(w io.Writer, frame []byte) {
	writeResponsesSSEChunk(w, f.repairFrame(responsesSSERecoverJSONFrame(frame, f.syntheticBreaks)))
}

// shouldFilterPrivateEvent reports whether an SSE event name or payload type must be
// dropped before reaching the downstream client. Internal WebSocket timing telemetry
// (responsesapi.*) and Meta subscription usage are always filtered. Official Codex
// clients keep codex.response.metadata but lose codex.rate_limits; standard Responses
// API clients lose every codex.* event.
func (f *responsesSSEFramer) shouldFilterPrivateEvent(streamEvent, payloadType string) bool {
	check := func(name string) bool {
		name = strings.TrimSpace(name)
		if name == "" {
			return false
		}
		if responsesSSEErrorEvent(name) {
			return false
		}

		// Always filter internal WebSocket timing telemetry and Meta subscription usage from SSE streams.
		if strings.HasPrefix(name, "responsesapi.") || name == "response.subscription_usage" {
			return true
		}

		// If official Codex client, preserve codex.response.metadata but filter rate limits.
		if f != nil && f.isCodexClient {
			if name == "codex.rate_limits" {
				return true
			}
			return false
		}

		// For standard Responses API clients: filter any codex.* private events, and the Codex
		// backend's moderation metadata, which is not a public Responses event: clients that parse
		// a closed event list fail on it.
		if strings.HasPrefix(name, "codex.") || name == "response.metadata" {
			return true
		}

		return false
	}

	return check(streamEvent) || check(payloadType)
}

func (f *responsesSSEFramer) repairFrame(frame []byte) []byte {
	payload, ok := responsesSSEDataPayload(frame)
	streamEvent := responsesSSEEventName(frame)
	if streamEvent != "" && f.shouldFilterPrivateEvent(streamEvent, "") {
		return nil
	}
	if !ok || len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return frame
	}

	payloadType := gjson.GetBytes(payload, "type").String()
	if f.shouldFilterPrivateEvent(streamEvent, payloadType) {
		return nil
	}
	if !json.Valid(payload) {
		return frame
	}

	switch payloadType {
	case "response.output_item.done":
		f.recordOutputItem(payload)
	case "response.completed":
		repaired := f.repairCompletedPayload(payload)
		if !bytes.Equal(repaired, payload) {
			return responsesSSEFrameWithData(frame, repaired)
		}
	}
	return frame
}

// responsesSSEEventName extracts the event name from the SSE "event:" line, if present.
func responsesSSEEventName(frame []byte) string {
	for _, line := range bytes.Split(frame, []byte("\n")) {
		trimmed := bytes.TrimSpace(bytes.TrimRight(line, "\r"))
		if bytes.HasPrefix(trimmed, []byte("event:")) {
			return strings.TrimSpace(string(trimmed[len("event:"):]))
		}
	}
	return ""
}

// responsesSSEErrorEvent reports whether the event type carries terminal error semantics.
func responsesSSEErrorEvent(eventType string) bool {
	switch eventType {
	case "response.failed", "response.error", "error":
		return true
	default:
		return false
	}
}

func responsesSSEDataPayload(frame []byte) ([]byte, bool) {
	var payload []byte
	found := false
	for _, line := range bytes.Split(frame, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(trimmed[len("data:"):])
		if found {
			payload = append(payload, '\n')
		}
		payload = append(payload, data...)
		found = true
	}
	return payload, found
}

func responsesSSERecoverJSONFrame(frame []byte, syntheticBreaks []int) []byte {
	if len(syntheticBreaks) == 0 {
		return frame
	}
	payload, found := responsesSSEDataPayload(frame)
	if found && json.Valid(payload) {
		return frame
	}

	// Consider only newlines inserted at chunk boundaries when recovering invalid JSON.
	positions := make([]int, 0, len(syntheticBreaks))
	for _, pos := range syntheticBreaks {
		if pos >= 0 && pos < len(frame) && frame[pos] == '\n' {
			positions = append(positions, pos)
		}
	}
	try := func(candidate []byte) []byte {
		recovered, ok := responsesSSEDataPayload(candidate)
		if !ok || !json.Valid(recovered) {
			return nil
		}
		return responsesSSEFrameWithData(candidate, recovered)
	}
	for i, pos := range positions {
		if i == 8 {
			break
		}
		candidate := make([]byte, 0, len(frame)-1)
		candidate = append(candidate, frame[:pos]...)
		candidate = append(candidate, frame[pos+1:]...)
		if recovered := try(candidate); recovered != nil {
			return recovered
		}
	}
	if len(positions) > 1 {
		candidate := make([]byte, 0, len(frame)-len(positions))
		start := 0
		for _, pos := range positions {
			candidate = append(candidate, frame[start:pos]...)
			start = pos + 1
		}
		candidate = append(candidate, frame[start:]...)
		if recovered := try(candidate); recovered != nil {
			return recovered
		}
	}
	return frame
}

func responsesSSEAppendChunk(pending []byte, syntheticBreaks *[]int, chunk []byte) []byte {
	if responsesSSENeedsLineBreak(pending, chunk) {
		*syntheticBreaks = append(*syntheticBreaks, len(pending))
		pending = append(pending, '\n')
	}
	return append(pending, chunk...)
}

func responsesSSEConsumeBreaks(syntheticBreaks []int, consumed int) []int {
	remaining := syntheticBreaks[:0]
	for _, pos := range syntheticBreaks {
		if pos >= consumed {
			remaining = append(remaining, pos-consumed)
		}
	}
	return remaining
}

func responsesSSEFrameWithData(frame, payload []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.Split(frame, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		out.Write(line)
		out.WriteByte('\n')
	}
	for _, line := range bytes.Split(payload, []byte("\n")) {
		out.WriteString("data: ")
		out.Write(line)
		out.WriteByte('\n')
	}
	out.WriteByte('\n')
	return out.Bytes()
}

func (f *responsesSSEFramer) recordOutputItem(payload []byte) {
	item := gjson.GetBytes(payload, "item")
	if !item.Exists() || !item.IsObject() || item.Get("type").String() == "" {
		return
	}

	if outputIndex := gjson.GetBytes(payload, "output_index"); outputIndex.Exists() {
		index := int(outputIndex.Int())
		if f.outputItems == nil {
			f.outputItems = make(map[int][]byte)
		}
		if _, exists := f.outputItems[index]; !exists {
			f.outputOrder = append(f.outputOrder, index)
		}
		f.outputItems[index] = append([]byte(nil), item.Raw...)
		return
	}

	f.unindexedOutputItems = append(f.unindexedOutputItems, append([]byte(nil), item.Raw...))
}

func (f *responsesSSEFramer) repairCompletedPayload(payload []byte) []byte {
	if len(f.outputOrder) == 0 && len(f.unindexedOutputItems) == 0 {
		return payload
	}
	output := gjson.GetBytes(payload, "response.output")
	if output.Exists() && (!output.IsArray() || len(output.Array()) > 0) {
		return payload
	}

	var outputJSON bytes.Buffer
	outputJSON.WriteByte('[')
	indexes := append([]int(nil), f.outputOrder...)
	sort.Ints(indexes)
	written := 0
	for _, index := range indexes {
		item, ok := f.outputItems[index]
		if !ok {
			continue
		}
		if written > 0 {
			outputJSON.WriteByte(',')
		}
		outputJSON.Write(item)
		written++
	}
	for _, item := range f.unindexedOutputItems {
		if written > 0 {
			outputJSON.WriteByte(',')
		}
		outputJSON.Write(item)
		written++
	}
	outputJSON.WriteByte(']')

	repaired, err := sjson.SetRawBytes(payload, "response.output", outputJSON.Bytes())
	if err != nil {
		return payload
	}
	return repaired
}

func responsesSSEFrameLen(chunk []byte) int {
	if len(chunk) == 0 {
		return 0
	}
	lf := bytes.Index(chunk, []byte("\n\n"))
	crlf := bytes.Index(chunk, []byte("\r\n\r\n"))
	switch {
	case lf < 0:
		if crlf < 0 {
			return 0
		}
		return crlf + 4
	case crlf < 0:
		return lf + 2
	case lf < crlf:
		return lf + 2
	default:
		return crlf + 4
	}
}

func responsesSSEStartsNewDataFrame(pending, chunk []byte) bool {
	trimmedPending := bytes.TrimSpace(pending)
	if len(trimmedPending) == 0 || responsesSSEHasField(trimmedPending, []byte("event:")) ||
		!responsesSSEHasField(trimmedPending, []byte("data:")) || !responsesSSEDataLinesValid(trimmedPending) {
		return false
	}
	trimmedChunk := bytes.TrimLeft(chunk, " \t\r\n")
	return bytes.HasPrefix(trimmedChunk, []byte("data:"))
}

func responsesSSENeedsMoreData(chunk []byte) bool {
	trimmed := bytes.TrimSpace(chunk)
	if len(trimmed) == 0 {
		return false
	}
	return responsesSSEHasField(trimmed, []byte("event:")) && !responsesSSEHasField(trimmed, []byte("data:"))
}

func responsesSSEHasField(chunk []byte, prefix []byte) bool {
	s := chunk
	for len(s) > 0 {
		line := s
		if i := bytes.IndexByte(s, '\n'); i >= 0 {
			line = s[:i]
			s = s[i+1:]
		} else {
			s = nil
		}
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func responsesSSECanEmitWithoutDelimiter(chunk []byte) bool {
	trimmed := bytes.TrimSpace(chunk)
	if len(trimmed) == 0 || responsesSSENeedsMoreData(trimmed) || !responsesSSEHasField(trimmed, []byte("data:")) {
		return false
	}
	return responsesSSEDataLinesValid(trimmed)
}

func responsesSSEChunkField(chunk []byte) (name string, complete, partial bool) {
	if len(chunk) == 0 {
		return "", false, false
	}
	for i, b := range chunk {
		if b == ':' || b == '\n' || b == '\r' {
			return string(chunk[:i]), true, false
		}
		if !(b >= 'a' && b <= 'z') && !(b >= 'A' && b <= 'Z') && !(b >= '0' && b <= '9') && b != '-' && b != '_' && b != '.' {
			return "", false, false
		}
	}
	return "", false, true
}

func responsesSSEHasEmptyEventData(chunk []byte) bool {
	if !responsesSSEHasField(chunk, []byte("event:")) {
		return false
	}
	payload, found := responsesSSEDataPayload(chunk)
	return found && len(bytes.TrimSpace(payload)) == 0
}

func responsesSSEDataLinesValid(chunk []byte) bool {
	s := chunk
	for len(s) > 0 {
		line := s
		if i := bytes.IndexByte(s, '\n'); i >= 0 {
			line = s[:i]
			s = s[i+1:]
		} else {
			s = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if !json.Valid(data) {
			return false
		}
	}
	return true
}

func responsesSSENeedsLineBreak(pending, chunk []byte) bool {
	if len(pending) == 0 || len(chunk) == 0 {
		return false
	}
	if bytes.HasSuffix(pending, []byte("\n")) || bytes.HasSuffix(pending, []byte("\r")) {
		return false
	}
	if chunk[0] == '\n' || chunk[0] == '\r' {
		return false
	}
	trimmed := bytes.TrimLeft(chunk, " \t")
	if len(trimmed) == 0 {
		return false
	}
	for _, prefix := range [][]byte{[]byte("data:"), []byte("event:"), []byte("id:"), []byte("retry:"), []byte(":")} {
		if bytes.HasPrefix(trimmed, prefix) {
			return !responsesSSEDataEndsInsideJSONString(pending)
		}
	}
	return false
}

func responsesSSEDataEndsInsideJSONString(chunk []byte) bool {
	payload, found := responsesSSEDataPayload(chunk)
	payload = bytes.TrimSpace(payload)
	if !found || len(payload) == 0 || (payload[0] != '{' && payload[0] != '[' && payload[0] != '"') {
		return false
	}
	inString := false
	escaped := false
	for _, b := range payload {
		if escaped {
			escaped = false
			continue
		}
		if inString && b == '\\' {
			escaped = true
			continue
		}
		if b == '"' {
			inString = !inString
		}
	}
	return inString
}

// OpenAIResponsesAPIHandler contains the handlers for OpenAIResponses API endpoints.
// It holds a pool of clients to interact with the backend service.
type OpenAIResponsesAPIHandler struct {
	*handlers.BaseAPIHandler
}

// NewOpenAIResponsesAPIHandler creates a new OpenAIResponses API handlers instance.
// It takes an BaseAPIHandler instance as input and returns an OpenAIResponsesAPIHandler.
//
// Parameters:
//   - apiHandlers: The base API handlers instance
//
// Returns:
//   - *OpenAIResponsesAPIHandler: A new OpenAIResponses API handlers instance
func NewOpenAIResponsesAPIHandler(apiHandlers *handlers.BaseAPIHandler) *OpenAIResponsesAPIHandler {
	return &OpenAIResponsesAPIHandler{
		BaseAPIHandler: apiHandlers,
	}
}

// HandlerType returns the identifier for this handler implementation.
func (h *OpenAIResponsesAPIHandler) HandlerType() string {
	return OpenaiResponse
}

// Models returns the OpenAIResponses-compatible model metadata supported by this handler.
func (h *OpenAIResponsesAPIHandler) Models() []map[string]any {
	// Get dynamic models from the global registry
	modelRegistry := registry.GetGlobalRegistry()
	return modelRegistry.GetAvailableModels("openai")
}

// OpenAIResponsesModels handles the /v1/models endpoint.
// It returns a list of available AI models with their capabilities
// and specifications in OpenAIResponses-compatible format.
func (h *OpenAIResponsesAPIHandler) OpenAIResponsesModels(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"object": "list",
		"data":   h.Models(),
	})
}

// Responses handles the /v1/responses endpoint.
// It determines whether the request is for a streaming or non-streaming response
// and calls the appropriate handler based on the model provider.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
func (h *OpenAIResponsesAPIHandler) Responses(c *gin.Context) {
	rawJSON, err := handlers.ReadRequestBody(c)
	// If data retrieval fails, return a 400 Bad Request error.
	if err != nil {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("Invalid request: %v", err),
				Type:    "invalid_request_error",
			},
		})
		return
	}

	// Check if the client requested a streaming response.
	streamResult := gjson.GetBytes(rawJSON, "stream")
	stream := streamResult.Type == gjson.True

	modelName := gjson.GetBytes(rawJSON, "model").String()
	if overrideEndpoint, ok := resolveEndpointOverride(modelName, openAIResponsesEndpoint); ok && overrideEndpoint == openAIChatEndpoint {
		chatJSON := responsesconverter.ConvertOpenAIResponsesRequestToOpenAIChatCompletions(modelName, rawJSON, stream)
		stream = gjson.GetBytes(chatJSON, "stream").Bool()
		if stream {
			h.handleStreamingResponseViaChat(c, rawJSON, chatJSON)
		} else {
			h.handleNonStreamingResponseViaChat(c, rawJSON, chatJSON)
		}
		return
	}

	if stream {
		h.handleStreamingResponse(c, rawJSON)
	} else {
		h.handleNonStreamingResponse(c, rawJSON)
	}

}

func (h *OpenAIResponsesAPIHandler) Compact(c *gin.Context) {
	rawJSON, err := handlers.ReadRequestBody(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("Invalid request: %v", err),
				Type:    "invalid_request_error",
			},
		})
		return
	}

	streamResult := gjson.GetBytes(rawJSON, "stream")
	if streamResult.Type == gjson.True {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "Streaming not supported for compact responses",
				Type:    "invalid_request_error",
			},
		})
		return
	}
	if streamResult.Exists() {
		if updated, err := sjson.DeleteBytes(rawJSON, "stream"); err == nil {
			rawJSON = updated
		}
	}
	// Compact requests reach the same strict upstream, so orphan tool outputs
	// without a call_id must be rewritten here too.
	rawJSON, _ = translatorcommon.SanitizeOrphanResponsesToolOutputsDoc(rawJSON)

	c.Header("Content-Type", "application/json")
	modelName := gjson.GetBytes(rawJSON, "model").String()
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, h.HandlerType(), modelName, rawJSON, "responses/compact")
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(resp)
	cliCancel()
}

// handleNonStreamingResponse handles non-streaming chat completion responses
// for Gemini models. It selects a client from the pool, sends the request, and
// aggregates the response before sending it back to the client in OpenAIResponses format.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
//   - rawJSON: The raw JSON bytes of the OpenAIResponses-compatible request
func (h *OpenAIResponsesAPIHandler) handleNonStreamingResponse(c *gin.Context, rawJSON []byte) {
	c.Header("Content-Type", "application/json")

	modelName := gjson.GetBytes(rawJSON, "model").String()
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)

	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, h.HandlerType(), modelName, rawJSON, "")
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(resp)
	cliCancel()
}

func (h *OpenAIResponsesAPIHandler) handleNonStreamingResponseViaChat(c *gin.Context, originalResponsesJSON, chatJSON []byte) {
	c.Header("Content-Type", "application/json")

	modelName := gjson.GetBytes(chatJSON, "model").String()
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, OpenAI, modelName, chatJSON, "")
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	var param any
	converted := responsesconverter.ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(cliCtx, modelName, originalResponsesJSON, originalResponsesJSON, resp, &param)
	if len(converted) == 0 {
		h.WriteErrorResponse(c, &interfaces.ErrorMessage{
			StatusCode: http.StatusInternalServerError,
			Error:      fmt.Errorf("failed to convert chat completion response to responses format"),
		})
		cliCancel(fmt.Errorf("response conversion failed"))
		return
	}
	_, _ = c.Writer.Write(converted)
	cliCancel()
}

// handleStreamingResponse handles streaming responses for Gemini models.
// It establishes a streaming connection with the backend service and forwards
// the response chunks to the client in real-time using Server-Sent Events.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
//   - rawJSON: The raw JSON bytes of the OpenAIResponses-compatible request
func (h *OpenAIResponsesAPIHandler) handleStreamingResponse(c *gin.Context, rawJSON []byte) {
	// Get the http.Flusher interface to manually flush the response.
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(http.StatusInternalServerError, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "Streaming not supported",
				Type:    "server_error",
			},
		})
		return
	}

	// New core execution path
	modelName := gjson.GetBytes(rawJSON, "model").String()
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	dataChan, upstreamHeaders, errChan := h.ExecuteStreamWithAuthManager(cliCtx, h.HandlerType(), modelName, rawJSON, "")

	setSSEHeaders := func() {
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("Access-Control-Allow-Origin", "*")
	}
	framer := &responsesSSEFramer{isCodexClient: isCodexResponsesClientRequest(c)}

	// Peek at the first chunk
	for {
		select {
		case <-c.Request.Context().Done():
			cliCancel(c.Request.Context().Err())
			return
		case errMsg, ok := <-errChan:
			if !ok {
				// Err channel closed cleanly; wait for data channel.
				errChan = nil
				continue
			}
			// Upstream failed immediately. Return proper error status and JSON.
			h.WriteErrorResponse(c, errMsg)
			if errMsg != nil {
				cliCancel(errMsg.Error)
			} else {
				cliCancel(nil)
			}
			return
		case chunk, ok := <-dataChan:
			if !ok {
				// Stream closed without data? Send headers and done.
				setSSEHeaders()
				handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
				_, _ = c.Writer.Write([]byte("\n"))
				flusher.Flush()
				cliCancel(nil)
				return
			}

			// Success! Set headers.
			setSSEHeaders()
			handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)

			// Write first chunk logic (matching forwardResponsesStream)
			framer.WriteChunk(c.Writer, chunk)
			flusher.Flush()

			// Continue
			h.forwardResponsesStream(c, flusher, func(err error) { cliCancel(err) }, dataChan, errChan, framer)
			return
		}
	}
}

func (h *OpenAIResponsesAPIHandler) handleStreamingResponseViaChat(c *gin.Context, originalResponsesJSON, chatJSON []byte) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(http.StatusInternalServerError, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "Streaming not supported",
				Type:    "server_error",
			},
		})
		return
	}

	modelName := gjson.GetBytes(chatJSON, "model").String()
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	dataChan, upstreamHeaders, errChan := h.ExecuteStreamWithAuthManager(cliCtx, OpenAI, modelName, chatJSON, "")
	var param any

	setSSEHeaders := func() {
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("Access-Control-Allow-Origin", "*")
	}

	for {
		select {
		case <-c.Request.Context().Done():
			cliCancel(c.Request.Context().Err())
			return
		case errMsg, ok := <-errChan:
			if !ok {
				errChan = nil
				continue
			}
			h.WriteErrorResponse(c, errMsg)
			if errMsg != nil {
				cliCancel(errMsg.Error)
			} else {
				cliCancel(nil)
			}
			return
		case chunk, ok := <-dataChan:
			if !ok {
				setSSEHeaders()
				handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
				_, _ = c.Writer.Write([]byte("\n"))
				flusher.Flush()
				cliCancel(nil)
				return
			}

			setSSEHeaders()
			handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
			writeChatAsResponsesChunk(c, cliCtx, modelName, originalResponsesJSON, chunk, &param)
			flusher.Flush()

			h.forwardChatAsResponsesStream(c, flusher, func(err error) { cliCancel(err) }, dataChan, errChan, cliCtx, modelName, originalResponsesJSON, &param)
			return
		}
	}
}

func writeChatAsResponsesChunk(c *gin.Context, ctx context.Context, modelName string, originalResponsesJSON, chunk []byte, param *any) {
	outputs := responsesconverter.ConvertOpenAIChatCompletionsResponseToOpenAIResponses(ctx, modelName, originalResponsesJSON, originalResponsesJSON, chunk, param)
	for _, out := range outputs {
		if len(out) == 0 {
			continue
		}
		if bytes.HasPrefix(out, []byte("event:")) {
			_, _ = c.Writer.Write([]byte("\n"))
		}
		_, _ = c.Writer.Write(out)
		_, _ = c.Writer.Write([]byte("\n"))
	}
}

func (h *OpenAIResponsesAPIHandler) forwardChatAsResponsesStream(c *gin.Context, flusher http.Flusher, cancel func(error), data <-chan []byte, errs <-chan *interfaces.ErrorMessage, ctx context.Context, modelName string, originalResponsesJSON []byte, param *any) {
	h.ForwardStream(c, flusher, cancel, data, errs, handlers.StreamForwardOptions{
		WriteChunk: func(chunk []byte) {
			outputs := responsesconverter.ConvertOpenAIChatCompletionsResponseToOpenAIResponses(ctx, modelName, originalResponsesJSON, originalResponsesJSON, chunk, param)
			for _, out := range outputs {
				if len(out) == 0 {
					continue
				}
				if bytes.HasPrefix(out, []byte("event:")) {
					_, _ = c.Writer.Write([]byte("\n"))
				}
				_, _ = c.Writer.Write(out)
				_, _ = c.Writer.Write([]byte("\n"))
			}
		},
		WriteTerminalError: func(errMsg *interfaces.ErrorMessage) {
			if errMsg == nil {
				return
			}
			status := http.StatusInternalServerError
			if errMsg.StatusCode > 0 {
				status = errMsg.StatusCode
			}
			errText := http.StatusText(status)
			if errMsg.Error != nil && errMsg.Error.Error() != "" {
				errText = errMsg.Error.Error()
			}
			body := handlers.BuildErrorResponseBody(status, errText)
			_, _ = fmt.Fprintf(c.Writer, "\nevent: error\ndata: %s\n\n", string(body))
		},
		WriteDone: func() {
			_, _ = c.Writer.Write([]byte("\n"))
		},
	})
}

func isResponsesStreamSensitiveKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	k = strings.ReplaceAll(k, "-", "_")
	if strings.Contains(k, "tokens") || strings.Contains(k, "token_count") || strings.Contains(k, "token_limit") || strings.Contains(k, "token_usage") {
		return false
	}
	switch k {
	case "authorization", "secret", "password", "passwd", "api_key", "apikey", "token", "access_token", "refresh_token", "id_token", "auth_token", "session_token", "api_token", "client_secret", "client_key":
		return true
	}
	return strings.HasSuffix(k, "_secret") ||
		strings.HasSuffix(k, "_password") ||
		strings.HasSuffix(k, "_api_key") ||
		strings.HasSuffix(k, "_token")
}

func sanitizeResponsesStreamErrorNode(val any) any {
	switch v := val.(type) {
	case string:
		return v
	case map[string]any:
		cleaned := make(map[string]any, len(v))
		for k, item := range v {
			if isResponsesStreamSensitiveKey(k) {
				cleaned[k] = "[REDACTED]"
				continue
			}
			cleaned[k] = sanitizeResponsesStreamErrorNode(item)
		}
		return cleaned
	case []any:
		cleaned := make([]any, len(v))
		for i, item := range v {
			cleaned[i] = sanitizeResponsesStreamErrorNode(item)
		}
		return cleaned
	default:
		return val
	}
}

// responsesStreamErrorText normalizes a raw upstream error payload for the Responses
// streaming error chunks: JSON payloads keep their nested structure with sensitive keys
// redacted recursively, while non-JSON text is passed through unchanged.
func responsesStreamErrorText(errText string, status int) string {
	trimmed := strings.TrimSpace(errText)
	if trimmed == "" {
		trimmed = http.StatusText(status)
	}
	if !json.Valid([]byte(trimmed)) {
		return trimmed
	}

	var root map[string]any
	dec := json.NewDecoder(bytes.NewReader([]byte(trimmed)))
	dec.UseNumber()
	if errUnmarshal := dec.Decode(&root); errUnmarshal != nil {
		return trimmed
	}

	errorNode, hasError := root["error"].(map[string]any)
	if !hasError {
		if resp, ok := root["response"].(map[string]any); ok {
			errorNode, hasError = resp["error"].(map[string]any)
		}
	}

	if hasError {
		cleanedError := sanitizeResponsesStreamErrorNode(errorNode)
		out := map[string]any{
			"error": cleanedError,
		}
		if seq, ok := root["sequence_number"]; ok {
			out["sequence_number"] = seq
		}
		data, errMarshal := json.Marshal(out)
		if errMarshal == nil {
			return string(data)
		}
	}

	cleanedRoot := sanitizeResponsesStreamErrorNode(root)
	data, errMarshal := json.Marshal(cleanedRoot)
	if errMarshal == nil {
		return string(data)
	}
	return http.StatusText(status)
}

func (h *OpenAIResponsesAPIHandler) forwardResponsesStream(c *gin.Context, flusher http.Flusher, cancel func(error), data <-chan []byte, errs <-chan *interfaces.ErrorMessage, framer *responsesSSEFramer) {
	if framer == nil {
		framer = &responsesSSEFramer{isCodexClient: isCodexResponsesClientRequest(c)}
	}
	h.ForwardStream(c, flusher, cancel, data, errs, handlers.StreamForwardOptions{
		WriteChunk: func(chunk []byte) {
			framer.WriteChunk(c.Writer, chunk)
		},
		WriteTerminalError: func(errMsg *interfaces.ErrorMessage) {
			framer.Flush(c.Writer)
			if errMsg == nil {
				return
			}
			status := http.StatusInternalServerError
			if errMsg.StatusCode > 0 {
				status = errMsg.StatusCode
			}
			errText := http.StatusText(status)
			if errMsg.Error != nil && errMsg.Error.Error() != "" {
				errText = errMsg.Error.Error()
			}
			seq := 0
			if origSeq := gjson.Get(errText, "sequence_number"); origSeq.Exists() {
				seq = int(origSeq.Int())
			}
			chunk := handlers.BuildOpenAIResponsesStreamErrorChunk(status, responsesStreamErrorText(errText, status), seq)
			_, _ = fmt.Fprintf(c.Writer, "\nevent: error\ndata: %s\n\n", string(chunk))
		},
		WriteDone: func() {
			framer.Flush(c.Writer)
			_, _ = c.Writer.Write([]byte("\n"))
		},
	})
}

// isCodexResponsesClientRequest reports whether the request originates from a Codex client,
// including launches with a custom originator that still send Codex-specific headers.
func isCodexResponsesClientRequest(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	userAgent := strings.TrimSpace(c.GetHeader("User-Agent"))
	if strings.HasPrefix(userAgent, "Codex Desktop/") ||
		strings.HasPrefix(userAgent, "codex-tui/") ||
		userAgent == "codex_cli_rs" ||
		strings.HasPrefix(userAgent, "codex_cli_rs/") ||
		strings.HasPrefix(userAgent, "codex_exec/") {
		return true
	}

	if originator := strings.ToLower(strings.TrimSpace(c.GetHeader("Originator"))); originator != "" {
		switch originator {
		case "codex desktop", "codex-tui", "codex_cli_rs":
			return true
		default:
			if strings.HasPrefix(originator, "codex desktop/") || strings.HasPrefix(originator, "codex-tui/") || strings.HasPrefix(originator, "codex_cli_rs/") {
				return true
			}
		}
	}

	// A relaunch or wrapper may replace the originator while still sending the
	// Codex-only window and turn headers, so treat those as proof of identity.
	return strings.TrimSpace(c.GetHeader("X-Codex-Window-Id")) != "" ||
		strings.TrimSpace(c.GetHeader("X-Codex-Turn-Metadata")) != ""
}
