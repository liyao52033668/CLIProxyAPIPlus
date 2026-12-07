package executor

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	kimiauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/kimi"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// KimiExecutor is a stateless executor for Kimi API using OpenAI-compatible chat completions.
type KimiExecutor struct {
	ClaudeExecutor
	cfg *config.Config
}

// NewKimiExecutor creates a new Kimi executor.
func NewKimiExecutor(cfg *config.Config) *KimiExecutor {
	return &KimiExecutor{
		ClaudeExecutor: ClaudeExecutor{
			cfg:                     cfg,
			requestLogProvider:      "kimi",
			usageProvider:           "kimi",
			thinkingProvider:        "kimi",
			upstreamModelNormalizer: normalizeKimiUpstreamModel,
		},
		cfg: cfg,
	}
}

// withKimiClaudeBaseURL returns a request-scoped Auth clone with base_url set to
// the Kimi coding API base for the auth's domain. The original auth is never
// mutated so shared scheduler auth objects keep their original attributes.
func withKimiClaudeBaseURL(auth *cliproxyauth.Auth) *cliproxyauth.Auth {
	baseURL := helps.ResolveKimiClaudeBaseURL(auth)
	cloned := auth.Clone()
	if cloned == nil {
		cloned = &cliproxyauth.Auth{}
	}
	attributes := make(map[string]string, len(cloned.Attributes)+1)
	for key, value := range cloned.Attributes {
		attributes[key] = value
	}
	attributes["base_url"] = baseURL
	cloned.Attributes = attributes
	return cloned
}

// Identifier returns the executor identifier.
func (e *KimiExecutor) Identifier() string { return "kimi" }

// RequestToFormat reports the upstream request format used after auth selection.
func (e *KimiExecutor) RequestToFormat(_ cliproxyexecutor.Request, opts cliproxyexecutor.Options) sdktranslator.Format {
	if opts.SourceFormat == sdktranslator.FormatClaude {
		return sdktranslator.FormatClaude
	}
	return sdktranslator.FormatOpenAI
}

// PrepareRequest injects Kimi credentials into the outgoing HTTP request.
func (e *KimiExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	token := kimiCreds(auth)
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects Kimi credentials into the request and executes it.
func (e *KimiExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("kimi executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// Execute performs a non-streaming chat completion request to Kimi.
func (e *KimiExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	from := opts.SourceFormat
	if from.String() == "claude" {
		return e.ClaudeExecutor.Execute(ctx, withKimiClaudeBaseURL(auth), req, opts)
	}

	if errExpand := helps.ExpandResponsesCompactionCapsules(&req, &opts, "kimi"); errExpand != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
	}
	if helps.HasResponsesCompactionTriggerRequest(req, opts) {
		return e.executeKimiResponsesCompaction(ctx, auth, req, opts)
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName

	token := kimiCreds(auth)

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	// Honor an explicit ResponseFormat when the caller pins one (compaction
	// summary round-trips pin both formats to skip translation); default to
	// the chat-completions wire format.
	to := opts.ResponseFormat
	if to == "" {
		to = sdktranslator.FromString("openai")
	}
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := bytes.Clone(originalPayloadSource)
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayload, false)
	body := sdktranslator.TranslateRequest(from, to, baseModel, bytes.Clone(req.Payload), false)

	// Strip kimi- prefix and any [1m] suffix for upstream API.
	upstreamModel := normalizeKimiUpstreamModel(baseModel)
	reporter.SetUpstreamModel(upstreamModel)
	body, err = sjson.SetBytes(body, "model", upstreamModel)
	if err != nil {
		return resp, fmt.Errorf("kimi executor: failed to set model in payload: %w", err)
	}

	body, err = thinking.ApplyThinking(body, req.Model, from.String(), "kimi", e.Identifier())
	if err != nil {
		return resp, err
	}

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequest(e.cfg, baseModel, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)
	var errNormalizeInput error
	body, errNormalizeInput = helps.NormalizeKimiResponsesInput(body)
	if errNormalizeInput != nil {
		return resp, fmt.Errorf("kimi executor: failed to normalize responses input: %w", errNormalizeInput)
	}
	body, err = normalizeKimiToolMessageLinks(body)
	if err != nil {
		return resp, err
	}
	body = util.CleanupOrphanedRequiredInTools(body)
	body = normalizeKimiTools(body)
	body = normalizeKimiTemperature(body)

	url := helps.ResolveKimiChatURL(auth)
	headers := make(http.Header)
	tmpReq := &http.Request{Header: headers}
	applyKimiHeadersWithAuth(tmpReq, token, false, auth)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(tmpReq, attrs)
	headers = tmpReq.Header

	_, data, respHeaders, errDo := helps.DoJSON(ctx, e.cfg, helps.UpstreamRequest{
		Provider: e.Identifier(),
		Auth:     auth,
		Method:   http.MethodPost,
		URL:      url,
		Headers:  headers,
		Body:     body,
	})
	if errDo != nil {
		return resp, toStatusErr(errDo)
	}
	reporter.ObserveResponseModel(data)
	reporter.Publish(ctx, helps.ParseOpenAIUsage(data))
	reporter.EnsurePublished(ctx)
	var param any
	// Note: TranslateNonStream uses req.Model (original with suffix) to preserve
	// the original model name in the response for client compatibility.
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, opts.OriginalRequest, body, data, &param)
	resp = cliproxyexecutor.Response{Payload: out, Headers: respHeaders}
	return resp, nil
}

// ExecuteStream performs a streaming chat completion request to Kimi.
func (e *KimiExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	from := opts.SourceFormat
	if from.String() == "claude" {
		return e.ClaudeExecutor.ExecuteStream(ctx, withKimiClaudeBaseURL(auth), req, opts)
	}

	if errExpand := helps.ExpandResponsesCompactionCapsules(&req, &opts, "kimi"); errExpand != nil {
		return nil, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
	}
	if helps.HasResponsesCompactionTriggerRequest(req, opts) {
		return e.executeKimiResponsesCompactionStream(ctx, auth, req, opts)
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	token := kimiCreds(auth)

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	to := sdktranslator.FromString("openai")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := bytes.Clone(originalPayloadSource)
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayload, true)
	body := sdktranslator.TranslateRequest(from, to, baseModel, bytes.Clone(req.Payload), true)

	// Strip kimi- prefix and any [1m] suffix for upstream API.
	upstreamModel := normalizeKimiUpstreamModel(baseModel)
	reporter.SetUpstreamModel(upstreamModel)
	body, err = sjson.SetBytes(body, "model", upstreamModel)
	if err != nil {
		return nil, fmt.Errorf("kimi executor: failed to set model in payload: %w", err)
	}

	body, err = thinking.ApplyThinking(body, req.Model, from.String(), "kimi", e.Identifier())
	if err != nil {
		return nil, err
	}

	body, err = sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		return nil, fmt.Errorf("kimi executor: failed to set stream_options in payload: %w", err)
	}
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequest(e.cfg, baseModel, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)
	var errNormalizeInputStream error
	body, errNormalizeInputStream = helps.NormalizeKimiResponsesInput(body)
	if errNormalizeInputStream != nil {
		return nil, fmt.Errorf("kimi executor: failed to normalize responses input: %w", errNormalizeInputStream)
	}
	body, err = normalizeKimiToolMessageLinks(body)
	if err != nil {
		return nil, err
	}
	body = util.CleanupOrphanedRequiredInTools(body)
	body = normalizeKimiTools(body)
	body = normalizeKimiTemperature(body)

	url := helps.ResolveKimiChatURL(auth)
	headers := make(http.Header)
	tmpReq := &http.Request{Header: headers}
	applyKimiHeadersWithAuth(tmpReq, token, true, auth)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(tmpReq, attrs)
	headers = tmpReq.Header

	httpResp, errDo := helps.DoStream(ctx, e.cfg, helps.UpstreamRequest{
		Provider: e.Identifier(),
		Auth:     auth,
		Method:   http.MethodPost,
		URL:      url,
		Headers:  headers,
		Body:     body,
	})
	if errDo != nil {
		return nil, toStatusErr(errDo)
	}
	out := make(chan cliproxyexecutor.StreamChunk, 16)
	go func() {
		defer close(out)
		defer helps.CloseResponseBody(e.Identifier(), httpResp.Body)
		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, 1_048_576) // 1MB
		var param any
		// terminalDelivered records that upstream sent a real completion signal.
		// A clean EOF without one means the stream was truncated mid-turn, so a
		// synthesized [DONE] would report success for a partial answer.
		var terminalDelivered bool
		var upstreamFailure error
		for scanner.Scan() {
			line := scanner.Bytes()
			// Once an upstream failure is detected, stop forwarding data
			// chunks. Remaining lines are consumed so the body is drained,
			// but no further translation or dispatch happens.
			if upstreamFailure != nil {
				continue
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			reporter.ObserveResponseModel(line)
			if detail, ok := helps.ParseOpenAIStreamUsage(line); ok {
				reporter.Publish(ctx, detail)
			}
			if kimiStreamLineTerminal(line) {
				terminalDelivered = true
			}
			if errUpstream := kimiStreamLineFailure(line); errUpstream != nil {
				upstreamFailure = errUpstream
				continue
			}
			chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, body, bytes.Clone(line), &param)
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					return
				}
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			reporter.PublishFailure(ctx, errScan)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		if upstreamFailure != nil {
			errFailure := statusErr{code: http.StatusBadGateway, msg: upstreamFailure.Error()}
			helps.RecordAPIResponseError(ctx, e.cfg, errFailure)
			reporter.PublishFailure(ctx, errFailure)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errFailure}:
			case <-ctx.Done():
			}
			return
		}
		if !terminalDelivered {
			errTruncated := statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("upstream stream ended without a terminal event: %v", io.ErrUnexpectedEOF)}
			helps.RecordAPIResponseError(ctx, e.cfg, errTruncated)
			reporter.PublishFailure(ctx, errTruncated)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errTruncated}:
			case <-ctx.Done():
			}
			return
		}
		doneChunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, body, []byte("[DONE]"), &param)
		for i := range doneChunks {
			select {
			case out <- cliproxyexecutor.StreamChunk{Payload: doneChunks[i]}:
			case <-ctx.Done():
				return
			}
		}
		reporter.EnsurePublished(ctx)
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

// kimiStreamLineTerminal reports whether an SSE line carries a terminal
// completion signal for either the OpenAI chat or Responses wire shape.
func kimiStreamLineTerminal(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return false
	}
	if bytes.Equal(trimmed, []byte("data: [DONE]")) || bytes.Equal(trimmed, []byte("data:[DONE]")) {
		return true
	}
	data := kimiStreamLineData(trimmed)
	if len(data) == 0 {
		return false
	}
	switch strings.TrimSpace(gjson.GetBytes(data, "type").String()) {
	case "response.completed", "response.incomplete", "response.done":
		return true
	}
	// An OpenAI chat completion ends with a non-empty finish_reason on any choice.
	for _, choice := range gjson.GetBytes(data, "choices").Array() {
		if strings.TrimSpace(choice.Get("finish_reason").String()) != "" {
			return true
		}
	}
	return false
}

// kimiStreamLineFailure returns the upstream error carried by an SSE line.
// It covers both explicit error payloads and Responses-style failure events.
func kimiStreamLineFailure(line []byte) error {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil
	}
	eventName := ""
	if bytes.HasPrefix(trimmed, []byte("event:")) {
		eventName = strings.TrimSpace(string(trimmed[len("event:"):]))
	}
	data := kimiStreamLineData(trimmed)
	if len(data) == 0 {
		if eventName == "error" || eventName == "response.failed" {
			return fmt.Errorf("upstream sent %s without a data payload", eventName)
		}
		return nil
	}
	switch dataType := strings.TrimSpace(gjson.GetBytes(data, "type").String()); dataType {
	case "error", "response.failed":
		if msg := strings.TrimSpace(gjson.GetBytes(data, "error.message").String()); msg != "" {
			return fmt.Errorf("%s: %s", dataType, msg)
		}
		if msg := strings.TrimSpace(gjson.GetBytes(data, "message").String()); msg != "" {
			return fmt.Errorf("%s: %s", dataType, msg)
		}
		return fmt.Errorf("upstream sent %s", dataType)
	}
	if eventName == "error" || eventName == "response.failed" {
		return fmt.Errorf("upstream sent %s", eventName)
	}
	return nil
}

// kimiStreamLineData returns the JSON payload of a "data:" SSE line.
func kimiStreamLineData(trimmed []byte) []byte {
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return nil
	}
	return bytes.TrimSpace(trimmed[len("data:"):])
}

// CountTokens estimates token count for Kimi requests.
func (e *KimiExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if errExpand := helps.ExpandResponsesCompactionCapsules(&req, &opts, "kimi"); errExpand != nil {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
	}
	return e.ClaudeExecutor.CountTokens(ctx, withKimiClaudeBaseURL(auth), req, opts)
}

func normalizeKimiToolMessageLinks(body []byte) ([]byte, error) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body, nil
	}

	messages := gjson.GetBytes(body, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return body, nil
	}

	msgs := messages.Array()
	out, dropped, err := filterKimiEmptyAssistantMessages(body, msgs)
	if err != nil {
		return body, err
	}
	if dropped > 0 {
		log.WithField("dropped_assistant_messages", dropped).Debug("kimi executor: dropped empty assistant messages")
	}

	messages = gjson.GetBytes(out, "messages")
	msgs = messages.Array()
	pending := make([]string, 0)
	patched := 0
	patchedReasoning := 0
	ambiguous := 0
	latestReasoning := ""
	hasLatestReasoning := false

	removePending := func(id string) {
		for idx := range pending {
			if pending[idx] != id {
				continue
			}
			pending = append(pending[:idx], pending[idx+1:]...)
			return
		}
	}

	for msgIdx := range msgs {
		msg := msgs[msgIdx]
		role := strings.TrimSpace(msg.Get("role").String())
		switch role {
		case "assistant":
			reasoning := msg.Get("reasoning_content")
			if reasoning.Exists() {
				reasoningText := reasoning.String()
				if strings.TrimSpace(reasoningText) != "" {
					latestReasoning = reasoningText
					hasLatestReasoning = true
				}
			}

			toolCalls := msg.Get("tool_calls")
			if !toolCalls.Exists() || !toolCalls.IsArray() || len(toolCalls.Array()) == 0 {
				continue
			}

			if !reasoning.Exists() || strings.TrimSpace(reasoning.String()) == "" {
				reasoningText := fallbackAssistantReasoning(msg, hasLatestReasoning, latestReasoning)
				path := fmt.Sprintf("messages.%d.reasoning_content", msgIdx)
				next, err := sjson.SetBytes(out, path, reasoningText)
				if err != nil {
					return body, fmt.Errorf("kimi executor: failed to set assistant reasoning_content: %w", err)
				}
				out = next
				patchedReasoning++
			}

			for _, tc := range toolCalls.Array() {
				id := strings.TrimSpace(tc.Get("id").String())
				if id == "" {
					continue
				}
				pending = append(pending, id)
			}
		case "tool":
			toolCallID := strings.TrimSpace(msg.Get("tool_call_id").String())
			if toolCallID == "" {
				toolCallID = strings.TrimSpace(msg.Get("call_id").String())
				if toolCallID != "" {
					path := fmt.Sprintf("messages.%d.tool_call_id", msgIdx)
					next, err := sjson.SetBytes(out, path, toolCallID)
					if err != nil {
						return body, fmt.Errorf("kimi executor: failed to set tool_call_id from call_id: %w", err)
					}
					out = next
					patched++
				}
			}
			if toolCallID == "" {
				if len(pending) == 1 {
					toolCallID = pending[0]
					path := fmt.Sprintf("messages.%d.tool_call_id", msgIdx)
					next, err := sjson.SetBytes(out, path, toolCallID)
					if err != nil {
						return body, fmt.Errorf("kimi executor: failed to infer tool_call_id: %w", err)
					}
					out = next
					patched++
				} else if len(pending) > 1 {
					ambiguous++
				}
			}
			if toolCallID != "" {
				removePending(toolCallID)
			}
		}
	}

	if patched > 0 || patchedReasoning > 0 {
		log.WithFields(log.Fields{
			"patched_tool_messages":      patched,
			"patched_reasoning_messages": patchedReasoning,
		}).Debug("kimi executor: normalized tool message fields")
	}
	if ambiguous > 0 {
		log.WithFields(log.Fields{
			"ambiguous_tool_messages": ambiguous,
			"pending_tool_calls":      len(pending),
		}).Warn("kimi executor: tool messages missing tool_call_id with ambiguous candidates")
	}

	return out, nil
}

func filterKimiEmptyAssistantMessages(body []byte, msgs []gjson.Result) ([]byte, int, error) {
	kept := make([]string, 0, len(msgs))
	dropped := 0
	for _, msg := range msgs {
		if shouldDropKimiAssistantMessage(msg) {
			dropped++
			continue
		}
		kept = append(kept, msg.Raw)
	}
	if dropped == 0 {
		return body, 0, nil
	}

	rawMessages := []byte("[" + strings.Join(kept, ",") + "]")
	out, err := sjson.SetRawBytes(body, "messages", rawMessages)
	if err != nil {
		return body, 0, fmt.Errorf("kimi executor: failed to drop empty assistant messages: %w", err)
	}
	return out, dropped, nil
}

func shouldDropKimiAssistantMessage(msg gjson.Result) bool {
	if strings.TrimSpace(msg.Get("role").String()) != "assistant" {
		return false
	}
	if hasKimiToolCalls(msg) || hasKimiLegacyFunctionCall(msg) || hasKimiAssistantReasoning(msg) {
		return false
	}
	return isKimiAssistantContentEmpty(msg.Get("content"))
}

func hasKimiToolCalls(msg gjson.Result) bool {
	toolCalls := msg.Get("tool_calls")
	return toolCalls.Exists() && toolCalls.IsArray() && len(toolCalls.Array()) > 0
}

func hasKimiLegacyFunctionCall(msg gjson.Result) bool {
	functionCall := msg.Get("function_call")
	if !functionCall.Exists() || functionCall.Type == gjson.Null {
		return false
	}
	if functionCall.IsObject() && strings.TrimSpace(functionCall.Raw) == "{}" {
		return false
	}
	return strings.TrimSpace(functionCall.Raw) != ""
}

func hasKimiAssistantReasoning(msg gjson.Result) bool {
	reasoning := msg.Get("reasoning_content")
	return reasoning.Exists() && strings.TrimSpace(reasoning.String()) != ""
}

func isKimiAssistantContentEmpty(content gjson.Result) bool {
	if !content.Exists() || content.Type == gjson.Null {
		return true
	}
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String()) == ""
	}
	if !content.IsArray() {
		return false
	}
	for _, part := range content.Array() {
		if !isKimiAssistantContentPartEmpty(part) {
			return false
		}
	}
	return true
}

func isKimiAssistantContentPartEmpty(part gjson.Result) bool {
	if !part.Exists() || part.Type == gjson.Null {
		return true
	}
	if part.Type == gjson.String {
		return strings.TrimSpace(part.String()) == ""
	}
	if !part.IsObject() {
		return false
	}
	if text := part.Get("text"); text.Exists() {
		return strings.TrimSpace(text.String()) == ""
	}
	if strings.TrimSpace(part.Get("type").String()) == "text" {
		return true
	}
	return strings.TrimSpace(part.Raw) == "{}"
}

func fallbackAssistantReasoning(msg gjson.Result, hasLatest bool, latest string) string {
	if hasLatest && strings.TrimSpace(latest) != "" {
		return latest
	}

	content := msg.Get("content")
	if content.Type == gjson.String {
		if text := strings.TrimSpace(content.String()); text != "" {
			return text
		}
	}
	if content.IsArray() {
		parts := make([]string, 0, len(content.Array()))
		for _, item := range content.Array() {
			text := strings.TrimSpace(item.Get("text").String())
			if text == "" {
				continue
			}
			parts = append(parts, text)
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}

	return "[reasoning unavailable]"
}

// Refresh refreshes the Kimi token using the refresh token.
func (e *KimiExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("kimi executor: refresh called")
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, fmt.Errorf("kimi executor: auth is nil")
	}
	// Expect refresh_token in metadata for OAuth-based accounts
	var refreshToken string
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["refresh_token"].(string); ok && strings.TrimSpace(v) != "" {
			refreshToken = v
		}
	}
	if strings.TrimSpace(refreshToken) == "" {
		// Nothing to refresh
		return auth, nil
	}

	domain := kimiauth.ResolveKimiDomainFromAuth(auth)
	client := kimiauth.NewDeviceFlowClientWithDomainDeviceIDAndProxyURL(e.cfg, domain, resolveKimiDeviceID(auth), auth.ProxyURL)
	if httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 30*time.Second); httpClient != nil {
		client.SetHTTPClient(httpClient)
	}
	td, err := client.RefreshToken(ctx, refreshToken)
	if err != nil {
		return nil, err
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.ExpiresAt > 0 {
		exp := time.Unix(td.ExpiresAt, 0).UTC().Format(time.RFC3339)
		auth.Metadata["expired"] = exp
	}
	if currentType, ok := auth.Metadata["type"].(string); !ok || currentType == "" {
		if kimiauth.IsKimiAIDomain(domain) {
			auth.Metadata["type"] = "kimi-ai"
		} else {
			auth.Metadata["type"] = "kimi"
		}
	}
	if _, ok := auth.Metadata["domain"]; !ok {
		auth.Metadata["domain"] = domain
	}
	if _, ok := auth.Metadata["base_url"]; !ok {
		auth.Metadata["base_url"] = helps.ResolveKimiBaseURL(auth)
	}
	if storage, ok := auth.Storage.(*kimiauth.KimiTokenStorage); ok && storage != nil {
		newStorage := *storage
		newStorage.AccessToken = td.AccessToken
		if td.RefreshToken != "" {
			newStorage.RefreshToken = td.RefreshToken
		}
		if td.ExpiresAt > 0 {
			newStorage.Expired = time.Unix(td.ExpiresAt, 0).UTC().Format(time.RFC3339)
		}
		if newStorage.Domain == "" {
			newStorage.Domain = domain
		}
		if newStorage.BaseURL == "" {
			newStorage.BaseURL = helps.ResolveKimiBaseURL(auth)
		}
		auth.Storage = &newStorage
	}
	now := time.Now().Format(time.RFC3339)
	auth.Metadata["last_refresh"] = now
	return auth, nil
}

// applyKimiHeaders sets required headers for Kimi API requests.
// Headers identify CLIProxyAPI with the current build version.
func applyKimiHeaders(r *http.Request, token string, stream bool) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("User-Agent", "CLIProxyAPI/"+buildinfo.Version)
	r.Header.Set("X-Msh-Platform", "CLIProxyAPI")
	r.Header.Set("X-Msh-Version", buildinfo.Version)
	r.Header.Set("X-Msh-Device-Name", getKimiHostname())
	r.Header.Set("X-Msh-Device-Model", getKimiDeviceModel())
	r.Header.Set("X-Msh-Device-Id", getKimiDeviceID())
	if stream {
		r.Header.Set("Accept", "text/event-stream")
		return
	}
	r.Header.Set("Accept", "application/json")
}

func resolveKimiDeviceIDFromAuth(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}

	deviceIDRaw, ok := auth.Metadata["device_id"]
	if !ok {
		return ""
	}

	deviceID, ok := deviceIDRaw.(string)
	if !ok {
		return ""
	}

	return strings.TrimSpace(deviceID)
}

func resolveKimiDeviceIDFromStorage(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}

	storage, ok := auth.Storage.(*kimiauth.KimiTokenStorage)
	if !ok || storage == nil {
		return ""
	}

	return strings.TrimSpace(storage.DeviceID)
}

func resolveKimiDeviceID(auth *cliproxyauth.Auth) string {
	deviceID := resolveKimiDeviceIDFromAuth(auth)
	if deviceID != "" {
		return deviceID
	}
	return resolveKimiDeviceIDFromStorage(auth)
}

func applyKimiHeadersWithAuth(r *http.Request, token string, stream bool, auth *cliproxyauth.Auth) {
	applyKimiHeaders(r, token, stream)

	if deviceID := resolveKimiDeviceID(auth); deviceID != "" {
		r.Header.Set("X-Msh-Device-Id", deviceID)
	}
}

// getKimiHostname returns the machine hostname.
func getKimiHostname() string {
	hostname, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return hostname
}

// getKimiDeviceModel returns a device model string matching kimi-cli format.
func getKimiDeviceModel() string {
	return fmt.Sprintf("%s %s", runtime.GOOS, runtime.GOARCH)
}

// getKimiDeviceID returns a stable device ID, matching kimi-cli storage location.
func getKimiDeviceID() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "cli-proxy-api-device"
	}
	// Check kimi-cli's device_id location first (platform-specific)
	var kimiShareDir string
	switch runtime.GOOS {
	case "darwin":
		kimiShareDir = filepath.Join(homeDir, "Library", "Application Support", "kimi")
	case "windows":
		appData := os.Getenv("APPDATA")
		if appData == "" {
			appData = filepath.Join(homeDir, "AppData", "Roaming")
		}
		kimiShareDir = filepath.Join(appData, "kimi")
	default: // linux and other unix-like
		kimiShareDir = filepath.Join(homeDir, ".local", "share", "kimi")
	}
	deviceIDPath := filepath.Join(kimiShareDir, "device_id")
	if data, err := os.ReadFile(deviceIDPath); err == nil {
		return strings.TrimSpace(string(data))
	}
	return "cli-proxy-api-device"
}

// kimiCreds extracts the access token from auth.
func kimiCreds(a *cliproxyauth.Auth) (token string) {
	if a == nil {
		return ""
	}
	// Check metadata first (OAuth flow stores tokens here)
	if a.Metadata != nil {
		if v, ok := a.Metadata["access_token"].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	// Fallback to attributes (API key style)
	if a.Attributes != nil {
		if v := a.Attributes["access_token"]; v != "" {
			return v
		}
		if v := a.Attributes["api_key"]; v != "" {
			return v
		}
	}
	return ""
}

// stripKimiPrefix removes the "kimi-" prefix from model names for the upstream API.
func stripKimiPrefix(model string) string {
	model = strings.TrimSpace(model)
	if strings.HasPrefix(strings.ToLower(model), "kimi-") {
		return model[5:]
	}
	return model
}

// normalizeKimiUpstreamModel returns the canonical upstream model ID for Kimi.
// It strips the CLIProxyAPI "kimi-" prefix and any Claude Code "[1m]" context
// suffix while preserving a trailing thinking suffix (e.g. "(1024)"), so that
// the upstream API receives IDs such as "k3(1024)" instead of "kimi-k3[1m](1024)".
// normalizeKimiUpstreamModel strips the CLIProxyAPI "kimi-" prefix and any Claude Code "[1m]" context
// suffix while preserving a trailing thinking suffix (e.g. "(1024)"), so that
// the upstream API receives IDs such as "k3(1024)" instead of "kimi-k3[1m](1024)".
// K2.8 and K2.7 Code aliases are remapped to the official Kimi Code model IDs before
// generic prefix stripping, so already-canonical IDs stay idempotent.
func normalizeKimiUpstreamModel(model string) string {
	model = strings.TrimSpace(model)
	parsed := thinking.ParseSuffix(model)
	base := strings.ToLower(strings.TrimSpace(parsed.ModelName))
	if strings.HasSuffix(base, "[1m]") {
		base = base[:len(base)-len("[1m]")]
	}
	var normalized string
	switch base {
	case "kimi-k2.8", "k2.8", "kimi-k2.8-code", "k2.8-code", "kimi-k2.8-preview", "k2.8-preview", "kimi-k2.7-code", "k2.7-code", "kimi-for-coding", "for-coding":
		normalized = "kimi-for-coding"
	case "kimi-k2.7-code-highspeed", "k2.7-code-highspeed", "kimi-for-coding-highspeed", "for-coding-highspeed":
		normalized = "kimi-for-coding-highspeed"
	default:
		normalized = stripKimiPrefix(base)
	}
	if parsed.HasSuffix {
		return normalized + "(" + parsed.RawSuffix + ")"
	}
	return normalized
}

// normalizeKimiTools normalizes tool and legacy function parameter schemas for Moonshot.
// It resolves and inlines local $ref pointers, strips $defs / definitions, and ensures
// parameters root objects declare an explicit type: "object".
func normalizeKimiTools(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	body = normalizeKimiToolList(body, "tools", true)
	body = normalizeKimiToolList(body, "functions", false)
	if input := gjson.GetBytes(body, "input"); input.Exists() && input.IsArray() {
		for idx, item := range input.Array() {
			switch strings.TrimSpace(item.Get("type").String()) {
			case "additional_tools", "tool_search_output":
				body = normalizeKimiToolList(body, fmt.Sprintf("input.%d.tools", idx), true)
			}
		}
	}
	return body
}

func normalizeKimiToolList(body []byte, arrayKey string, isTools bool) []byte {
	items := gjson.GetBytes(body, arrayKey)
	normalized, changed := normalizeKimiToolArray(items, isTools)
	if !changed {
		return body
	}

	out, errSetRaw := sjson.SetRawBytes(body, arrayKey, normalized)
	if errSetRaw != nil {
		return body
	}
	return out
}

func normalizeKimiToolArray(items gjson.Result, isTools bool) ([]byte, bool) {
	if !items.Exists() || !items.IsArray() {
		return nil, false
	}
	arr := items.Array()
	if len(arr) == 0 {
		return nil, false
	}

	changed := false
	updatedItems := make([][]byte, 0, len(arr))
	for _, item := range arr {
		itemRaw := []byte(item.Raw)
		if isTools && strings.TrimSpace(item.Get("type").String()) == "namespace" {
			for _, nestedKey := range []string{"tools", "children"} {
				if nested := gjson.GetBytes(itemRaw, nestedKey); nested.Exists() && nested.IsArray() {
					if normalizedNested, nestedChanged := normalizeKimiToolArray(nested, true); nestedChanged {
						if updated, errSet := sjson.SetRawBytes(itemRaw, nestedKey, normalizedNested); errSet == nil {
							itemRaw = updated
							changed = true
						}
					}
				}
			}
		}
		var paramPath string
		if isTools && item.Get("function.parameters").Exists() {
			paramPath = "function.parameters"
		} else if item.Get("parameters").Exists() {
			paramPath = "parameters"
		}

		if paramPath != "" {
			rawParams := item.Get(paramPath)
			if rawParams.IsObject() {
				normalizedParams := normalizeKimiParametersSchema(rawParams.Raw)
				if normalizedParams != rawParams.Raw {
					if updated, errSet := sjson.SetRawBytes(itemRaw, paramPath, []byte(normalizedParams)); errSet == nil {
						itemRaw = updated
						changed = true
					}
				}
			}
		}
		updatedItems = append(updatedItems, itemRaw)
	}

	if !changed {
		return nil, false
	}
	return helps.JoinRawJSONArray(updatedItems), true
}

func normalizeKimiParametersSchema(paramsRaw string) string {
	if strings.TrimSpace(paramsRaw) == "" {
		return paramsRaw
	}

	inlined := util.InlineLocalRefs(paramsRaw)
	paramBytes := []byte(inlined)

	if inlinedDefs := gjson.GetBytes(paramBytes, "$defs"); inlinedDefs.Exists() {
		paramBytes, _ = sjson.DeleteBytes(paramBytes, "$defs")
	}
	if inlinedDefinitions := gjson.GetBytes(paramBytes, "definitions"); inlinedDefinitions.Exists() {
		paramBytes, _ = sjson.DeleteBytes(paramBytes, "definitions")
	}

	if rootType := gjson.GetBytes(paramBytes, "type"); !rootType.Exists() {
		paramBytes, _ = sjson.SetBytes(paramBytes, "type", "object")
	}

	return string(paramBytes)
}

// normalizeKimiTemperature normalizes or strips the temperature parameter for Kimi upstream.
// Upstream enforces strict temperature values based on thinking mode:
// - Thinking disabled: only temperature 0.6 is accepted (or absent).
// - Thinking enabled: only temperature 1.0 is accepted (or absent).
// If a client specifies an invalid temperature, stripping it allows the upstream
// to apply its safe model default and avoids a 400 Bad Request error.
func normalizeKimiTemperature(body []byte) []byte {
	tempRes := gjson.GetBytes(body, "temperature")
	if !tempRes.Exists() {
		return body
	}
	thinkingType := gjson.GetBytes(body, "thinking.type").String()
	if strings.EqualFold(thinkingType, "disabled") {
		if tempRes.Float() != 0.6 {
			body, _ = sjson.DeleteBytes(body, "temperature")
		}
		return body
	}
	// Default / enabled thinking requires temperature 1.0.
	if tempRes.Float() != 1.0 {
		body, _ = sjson.DeleteBytes(body, "temperature")
	}
	return body
}

func (e *KimiExecutor) executeKimiResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryPayload := helps.PrepareAntigravityCompactionSummaryPayload(helps.ResponsesCompactionSourcePayload(req, opts), baseModel)
	summaryReq := cliproxyexecutor.Request{
		Model:    req.Model,
		Payload:  summaryPayload,
		Metadata: req.Metadata,
	}
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	// Use identical source/target formats so both translation lookups miss and
	// the summary payload + response pass through untranslated: the fork's Kimi
	// wire path is chat-completions based, but the compaction summary protocol is
	// native Responses; the registered openai->openai-response response translator
	// would otherwise mangle the Responses-format summary body.
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse

	summaryResp, errSummary := e.Execute(ctx, auth, summaryReq, summaryOpts)
	if errSummary != nil {
		return resp, errSummary
	}
	summaryResponsesPayload := summaryResp.Payload
	if !gjson.GetBytes(summaryResp.Payload, "output").IsArray() {
		// The wire path is chat-completions based; when the upstream returned a
		// chat completion instead of a Responses body, convert it to the
		// Responses message shape the builder expects.
		converted, errConv := helps.ChatCompletionToResponsesSummaryPayload(summaryResp.Payload)
		if errConv != nil {
			return resp, statusErr{code: http.StatusBadGateway, msg: errConv.Error()}
		}
		summaryResponsesPayload = converted
	}
	respPayload, errBuild := helps.BuildResponsesCompactionResponseFromSummary(baseModel, summaryResponsesPayload)
	if errBuild != nil {
		return resp, statusErr{code: http.StatusBadGateway, msg: errBuild.Error()}
	}
	return cliproxyexecutor.Response{
		Payload: respPayload,
		Headers: summaryResp.Headers,
	}, nil
}

func (e *KimiExecutor) executeKimiResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeKimiResponsesCompaction(ctx, auth, req, opts)
	if errSummary != nil {
		return nil, errSummary
	}
	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, summaryResp.Payload)
	if errChunks != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: errChunks.Error()}
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := summaryResp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}
