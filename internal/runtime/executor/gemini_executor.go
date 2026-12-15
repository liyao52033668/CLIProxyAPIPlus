// Package executor provides runtime execution capabilities for various AI service providers.
// It includes stateless executors that handle API requests, streaming responses,
// token counting, and authentication refresh for different AI service providers.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// glEndpoint is the base URL for the Google Generative Language API.
	glEndpoint = "https://generativelanguage.googleapis.com"

	// glAPIVersion is the API version used for Gemini requests.
	glAPIVersion = "v1beta"

	// streamScannerBuffer is the maximum buffer size for SSE stream scanning.
	streamScannerBuffer = 4 << 20
)

// GeminiExecutor is a stateless executor for the official Gemini API using API keys.
// It handles both API key and OAuth bearer token authentication, supporting both
// regular and streaming requests to the Google Generative Language API.
type GeminiExecutor struct {
	// cfg holds the application configuration.
	cfg *config.Config
}

// NewGeminiExecutor creates a new Gemini executor instance.
//
// Parameters:
//   - cfg: The application configuration
//
// Returns:
//   - *GeminiExecutor: A new Gemini executor instance
func NewGeminiExecutor(cfg *config.Config) *GeminiExecutor {
	return &GeminiExecutor{cfg: cfg}
}

// Identifier returns the executor identifier.
func (e *GeminiExecutor) Identifier() string { return "gemini" }

// PrepareRequest injects Gemini credentials into the outgoing HTTP request.
func (e *GeminiExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, bearer := geminiCreds(auth)
	if apiKey != "" {
		req.Header.Set("x-goog-api-key", apiKey)
		req.Header.Del("Authorization")
	} else if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Del("x-goog-api-key")
	}
	applyGeminiHeaders(req, auth)
	return nil
}

// HttpRequest injects Gemini credentials into the request and executes it.
func (e *GeminiExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("gemini executor: request is nil")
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

// Execute performs a non-streaming request to the Gemini API.
// It translates the request to Gemini format, sends it to the API, and translates
// the response back to the requested format.
//
// Parameters:
//   - ctx: The context for the request
//   - auth: The authentication information
//   - req: The request to execute
//   - opts: Additional execution options
//
// Returns:
//   - cliproxyexecutor.Response: The response from the API
//   - error: An error if the request fails
func (e *GeminiExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if opts.Alt == "responses/compact" {
		return resp, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, bearer := geminiCreds(auth)

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	// Official Gemini API via API key or OAuth bearer
	from := opts.SourceFormat
	to := sdktranslator.FromString("gemini")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayload, false)
	body := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, false)

	body, err = thinking.ApplyThinking(body, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return resp, err
	}

	body = fixGeminiImageAspectRatio(baseModel, body)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequest(e.cfg, baseModel, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)
	body, _ = sjson.SetBytes(body, "model", baseModel)
	body = capGeminiMaxOutputTokens(body, baseModel)
	body = helps.EnsureGeminiLeadingUserContent(body, "contents")

	action := "generateContent"
	if req.Metadata != nil {
		if a, _ := req.Metadata["action"].(string); a == "countTokens" {
			action = "countTokens"
		}
	}
	if action != "countTokens" {
		body = helps.EnsureGeminiTrailingUserContent(body, "contents")
	}
	baseURL := resolveGeminiBaseURL(auth)
	url := fmt.Sprintf("%s/%s/models/%s:%s", baseURL, glAPIVersion, baseModel, action)
	if opts.Alt != "" && action != "countTokens" {
		url = url + fmt.Sprintf("?$alt=%s", opts.Alt)
	}

	body, _ = sjson.DeleteBytes(body, "session_id")

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	if apiKey != "" {
		headers.Set("x-goog-api-key", apiKey)
	} else if bearer != "" {
		headers.Set("Authorization", "Bearer "+bearer)
	}
	tmpReq := &http.Request{Header: headers}
	applyGeminiHeaders(tmpReq, auth)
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
	if blockMsg, blocked := geminiPromptBlockErrorMessage(data); blocked {
		err = statusErr{code: http.StatusBadGateway, msg: blockMsg}
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		reporter.PublishFailureWithDetail(ctx, helps.ParseGeminiUsage(data), err)
		reporter.EnsurePublished(ctx)
		return cliproxyexecutor.Response{}, err
	}
	if action != "countTokens" {
		// An abnormal termination (malformed function call / malformed response)
		// with no visible output is a retryable upstream failure, not an empty
		// successful answer.
		if _, zeroErrMsg, zeroOutput := helps.CheckGeminiZeroOutputNonStream(from, data, false); zeroOutput {
			err = newGeminiZeroOutputStatusErr(zeroErrMsg)
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, helps.ParseGeminiUsage(data), err)
			reporter.EnsurePublished(ctx)
			return cliproxyexecutor.Response{}, err
		}
	}
	reporter.Publish(ctx, helps.ParseGeminiUsage(data))
	reporter.EnsurePublished(ctx)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, opts.OriginalRequest, body, data, &param)
	resp = cliproxyexecutor.Response{Payload: out, Headers: respHeaders}
	return resp, nil
}

// ExecuteStream performs a streaming request to the Gemini API.
func (e *GeminiExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, bearer := geminiCreds(auth)

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	to := sdktranslator.FromString("gemini")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayload, true)
	body := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, true)

	body, err = thinking.ApplyThinking(body, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return nil, err
	}

	body = fixGeminiImageAspectRatio(baseModel, body)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequest(e.cfg, baseModel, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)
	body, _ = sjson.SetBytes(body, "model", baseModel)
	body = capGeminiMaxOutputTokens(body, baseModel)
	body = helps.EnsureGeminiBoundaryUserContent(body, "contents")

	baseURL := resolveGeminiBaseURL(auth)
	url := fmt.Sprintf("%s/%s/models/%s:%s", baseURL, glAPIVersion, baseModel, "streamGenerateContent")
	if opts.Alt == "" {
		url = url + "?alt=sse"
	} else {
		url = url + fmt.Sprintf("?$alt=%s", opts.Alt)
	}

	body, _ = sjson.DeleteBytes(body, "session_id")

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	if apiKey != "" {
		headers.Set("x-goog-api-key", apiKey)
	} else {
		headers.Set("Authorization", "Bearer "+bearer)
	}
	tmpReq := &http.Request{Header: headers}
	applyGeminiHeaders(tmpReq, auth)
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
	out := runGeminiSSEStream(ctx, geminiSSEStreamConfig{
		cfg:            e.cfg,
		identifier:     e.Identifier(),
		body:           httpResp.Body,
		from:           from,
		to:             to,
		model:          req.Model,
		originalReq:    opts.OriginalRequest,
		translatedBody: body,
		reporter:       reporter,
		useZeroGuard:   true,
	})
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

type geminiSSEStreamConfig struct {
	cfg            *config.Config
	identifier     string
	body           io.ReadCloser
	from           sdktranslator.Format
	to             sdktranslator.Format
	model          string
	originalReq    []byte
	translatedBody []byte
	reporter       *helps.UsageReporter
	useZeroGuard   bool
}

func geminiFormatRequiresFinishReason(from sdktranslator.Format) bool {
	return from == sdktranslator.FormatClaude ||
		from == sdktranslator.FormatOpenAI ||
		from == sdktranslator.FormatOpenAIResponse
}

// stripGeminiUsageMetadataValidated drops usageMetadata unless finishReason is
// present on an already-validated JSON frame, avoiding redundant full-buffer
// gjson.ValidBytes scans on hot streaming frames.
func stripGeminiUsageMetadataValidated(payload []byte) ([]byte, bool) {
	if len(payload) == 0 || !bytes.Contains(payload, []byte(`"usageMetadata"`)) {
		return payload, false
	}
	finishReason := gjson.GetBytes(payload, "candidates.0.finishReason")
	if !finishReason.Exists() {
		finishReason = gjson.GetBytes(payload, "response.candidates.0.finishReason")
	}
	if finishReason.Exists() && strings.TrimSpace(finishReason.String()) != "" {
		return payload, false
	}
	cleaned := payload
	changed := false
	if usageMetadata := gjson.GetBytes(cleaned, "usageMetadata"); usageMetadata.Exists() {
		cleaned, _ = sjson.SetRawBytes(cleaned, "cpaUsageMetadata", []byte(usageMetadata.Raw))
		cleaned, _ = sjson.DeleteBytes(cleaned, "usageMetadata")
		changed = true
	}
	if usageMetadata := gjson.GetBytes(cleaned, "response.usageMetadata"); usageMetadata.Exists() {
		cleaned, _ = sjson.SetRawBytes(cleaned, "response.cpaUsageMetadata", []byte(usageMetadata.Raw))
		cleaned, _ = sjson.DeleteBytes(cleaned, "response.usageMetadata")
		changed = true
	}
	return cleaned, changed
}

// runGeminiSSEStream drives the shared SSE JSON assembly, usage tracking,
// in-band error/prompt-block detection, finishReason truncation guard, and
// translation loop for Gemini and Vertex streaming responses.
func runGeminiSSEStream(ctx context.Context, sc geminiSSEStreamConfig) <-chan cliproxyexecutor.StreamChunk {
	out := make(chan cliproxyexecutor.StreamChunk, 16)
	go func() {
		defer close(out)
		defer sc.reporter.EnsurePublished(ctx)
		defer helps.CloseResponseBody(sc.identifier, sc.body)
		var streamUsage helps.StreamUsageBuffer
		var terminalDelivered bool
		defer func() {
			if errContext := ctx.Err(); errContext != nil && !terminalDelivered {
				streamUsage.PublishFailure(ctx, sc.reporter, errContext)
				return
			}
			streamUsage.Publish(ctx, sc.reporter)
		}()

		scanner := bufio.NewScanner(sc.body)
		scanner.Buffer(make([]byte, 0, 64*1024), streamScannerBuffer)
		var param any
		var sawFinishReason bool
		var zeroOutputGuard *helps.GeminiZeroOutputStreamGuard
		if sc.useZeroGuard {
			// zeroOutputGuard withholds leading contentless frames and converts an
			// abnormal zero-output termination into a retryable 502 before the
			// downstream response is committed.
			zeroOutputGuard = helps.NewGeminiZeroOutputStreamGuard(false, sc.from)
		}

		failStream := func(streamErr error) {
			helps.RecordAPIResponseError(ctx, sc.cfg, streamErr)
			if !streamUsage.PublishFailure(ctx, sc.reporter, streamErr) {
				sc.reporter.PublishFailure(ctx, streamErr)
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
			case <-ctx.Done():
			}
		}

		emitTranslatedPayload := func(payload []byte) bool {
			lines := sdktranslator.TranslateStream(ctx, sc.to, sc.from, sc.model, sc.originalReq, sc.translatedBody, payload, &param)
			for i := range lines {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: lines[i]}:
					if zeroOutputGuard != nil && len(lines[i]) > 0 {
						zeroOutputGuard.MarkEmitted()
					}
					if helps.IsGeminiTerminalStreamChunk(lines[i]) {
						terminalDelivered = true
					}
				case <-ctx.Done():
					return false
				}
			}
			return true
		}

		emitPayload := func(raw []byte) bool {
			if zeroOutputGuard == nil {
				return emitTranslatedPayload(raw)
			}
			shells, action, finishReason := zeroOutputGuard.Observe(raw)
			switch action {
			case helps.GeminiZeroOutputContinue:
				return true
			case helps.GeminiZeroOutputFailNow:
				failStream(statusErr{code: http.StatusBadGateway, msg: helps.GeminiZeroOutputErrorMessage(sc.from, finishReason)})
				return false
			case helps.GeminiZeroOutputEmitErrorThenFail:
				errFrame := zeroOutputGuard.AbnormalFrame()
				if len(errFrame) == 0 {
					errFrame = raw
				}
				if !emitTranslatedPayload(errFrame) {
					return false
				}
				failStream(statusErr{code: http.StatusBadGateway, msg: helps.GeminiZeroOutputErrorMessage(sc.from, finishReason)})
				return false
			default:
				for _, shell := range shells {
					if !emitTranslatedPayload(shell) {
						return false
					}
				}
				return emitTranslatedPayload(raw)
			}
		}

		sseJSON := helps.NewSSEJSONAssembler(streamScannerBuffer)
		eofDrained := false
		for {
			var frames [][]byte
			if !eofDrained && scanner.Scan() {
				line := scanner.Bytes()
				helps.AppendAPIResponseChunk(ctx, sc.cfg, line)
				frames = sseJSON.PushFrames(line)
			} else if !eofDrained && scanner.Err() == nil {
				eofDrained = true
				frames = sseJSON.Drain()
			} else {
				break
			}
			for _, frame := range frames {
				// Frames emitted by SSEJSONAssembler are already JSON-validated and owned.
				payload := normalizeGeminiSSEFrame(frame)
				if len(payload) == 0 {
					continue
				}
				sc.reporter.ObserveResponseModel(payload)
				if detail, ok := helps.ParseGeminiStreamUsage(payload); ok {
					streamUsage.Observe(detail, true)
				}
				if filtered, changed := stripGeminiUsageMetadataValidated(payload); changed {
					payload = filtered
				}
				if inBandErr, hasInBandErr := geminiInBandErrorValidated(payload); hasInBandErr {
					failStream(inBandErr)
					return
				}
				if blockMsg, blocked := geminiPromptBlockErrorMessage(payload); blocked {
					failStream(statusErr{code: http.StatusBadGateway, msg: blockMsg})
					return
				}
				if !sawFinishReason && geminiStreamHasFinishSignal(payload) {
					sawFinishReason = true
				}
				if !emitPayload(payload) {
					return
				}
			}
		}

		if errScan := scanner.Err(); errScan != nil {
			if terminalDelivered && errors.Is(errScan, context.Canceled) {
				return
			}
			failStream(errScan)
			return
		}
		if ctx.Err() != nil {
			return
		}
		if zeroOutputGuard != nil && zeroOutputGuard.HasAbnormalFinish() {
			// A latched abnormal zero-output termination must fail even when the
			// upstream closed cleanly, so check it before announcing completion.
			_, action, finishReason := zeroOutputGuard.Finalize()
			if action == helps.GeminiZeroOutputEmitErrorThenFail {
				errFrame := zeroOutputGuard.AbnormalFrame()
				if len(errFrame) == 0 {
					errFrame = []byte("[DONE]")
				}
				if !emitTranslatedPayload(errFrame) {
					return
				}
			}
			failStream(statusErr{code: http.StatusBadGateway, msg: helps.GeminiZeroOutputErrorMessage(sc.from, finishReason)})
			return
		}
		// Formats that require explicit termination signals should error on truncation
		// rather than silently completing with incomplete data.
		if geminiFormatRequiresFinishReason(sc.from) && !sawFinishReason {
			failStream(statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before finishReason"})
			return
		}
		// Flush any shell frames the guard withheld while waiting for content.
		if zeroOutputGuard != nil {
			if shells, action, _ := zeroOutputGuard.Finalize(); action == helps.GeminiZeroOutputEmit {
				for _, shell := range shells {
					if !emitTranslatedPayload(shell) {
						return
					}
				}
			}
		}
		if !emitTranslatedPayload([]byte("[DONE]")) {
			return
		}
		sc.reporter.EnsurePublished(ctx)
	}()
	return out
}

// normalizeGeminiSSEFrame unwraps single-element Google RPC error arrays and
// compacts multi-line JSON frames onto a single line for downstream SSE handling.
func normalizeGeminiSSEFrame(frame []byte) []byte {
	trimmed := bytes.TrimSpace(helps.UnwrapGoogleRPCErrorObjectBytes(frame))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	if bytes.IndexByte(trimmed, '\n') < 0 && bytes.IndexByte(trimmed, '\r') < 0 {
		return trimmed
	}
	var compacted bytes.Buffer
	if errCompact := json.Compact(&compacted, trimmed); errCompact == nil {
		return compacted.Bytes()
	}
	return trimmed
}

func parseGeminiInBandErrorInt(res gjson.Result) (int, bool) {
	if !res.Exists() {
		return 0, false
	}
	var raw string
	switch res.Type {
	case gjson.Number:
		raw = strings.TrimSpace(res.Raw)
	case gjson.String:
		raw = strings.TrimSpace(res.String())
	default:
		return 0, false
	}
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	val, errParse := strconv.ParseInt(raw, 10, 64)
	if errParse != nil || val <= 0 || val > math.MaxInt {
		return 0, false
	}
	return int(val), true
}

// geminiInBandError extracts an in-band JSON error frame (error or response.error)
// from an HTTP 200 Gemini SSE payload that contains no candidates.
func geminiInBandError(payload []byte) (statusErr, bool) {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return statusErr{}, false
	}
	return geminiInBandErrorValidated(payload)
}

func geminiInBandErrorValidated(payload []byte) (statusErr, bool) {
	if len(payload) == 0 || !bytes.Contains(payload, []byte(`"error"`)) {
		return statusErr{}, false
	}
	for _, cPath := range []string{"candidates", "response.candidates"} {
		if candidates := gjson.GetBytes(payload, cPath); candidates.IsArray() && len(candidates.Array()) > 0 {
			return statusErr{}, false
		}
	}
	var errorResult gjson.Result
	for _, errPath := range []string{"error", "response.error"} {
		candidate := gjson.GetBytes(payload, errPath)
		if !candidate.Exists() {
			continue
		}
		if candidate.IsObject() || (candidate.Type == gjson.String && strings.TrimSpace(candidate.String()) != "") {
			errorResult = candidate
			break
		}
	}
	if !errorResult.Exists() {
		return statusErr{}, false
	}
	code, hasCode := parseGeminiInBandErrorInt(errorResult.Get("code"))
	if !hasCode {
		code, _ = parseGeminiInBandErrorInt(errorResult.Get("status_code"))
	} else if code < http.StatusBadRequest || code > 599 {
		if sc, hasSC := parseGeminiInBandErrorInt(errorResult.Get("status_code")); hasSC && sc >= http.StatusBadRequest && sc <= 599 {
			code = sc
		}
	}
	var status string
	if statusRes := errorResult.Get("status"); statusRes.Exists() && statusRes.Type == gjson.String {
		status = statusRes.String()
	}
	statusCode := helps.MapGoogleRPCStatusToHTTP(code, status)
	return newGeminiInBandStatusErr(statusCode, payload), true
}

// newGeminiInBandStatusErr builds a status error for an in-band SSE error frame.
// In-band frames arrive inside an HTTP 200 SSE response, so no Retry-After header
// is inherited, while structured body retry hints (RetryInfo / quotaResetDelay)
// are extracted for 429 rate-limit frames.
func newGeminiInBandStatusErr(statusCode int, body []byte) statusErr {
	se := statusErr{code: statusCode, msg: string(body)}
	if statusCode == http.StatusTooManyRequests {
		if retryAfter, errParse := helps.ParseRetryDelay(body); errParse == nil && retryAfter != nil {
			se.retryAfter = retryAfter
		}
	}
	return se
}

// geminiPromptBlockErrorMessage reports a candidate-less promptFeedback.blockReason
// rejection so executors can surface it as an explicit error instead of an empty
// success response with no content.
func geminiPromptBlockErrorMessage(payload []byte) (string, bool) {
	if len(payload) == 0 {
		return "", false
	}
	for _, cPath := range []string{"candidates", "response.candidates"} {
		if candidates := gjson.GetBytes(payload, cPath); candidates.IsArray() && len(candidates.Array()) > 0 {
			return "", false
		}
	}
	for _, prefix := range []string{"promptFeedback", "response.promptFeedback"} {
		reason := strings.TrimSpace(gjson.GetBytes(payload, prefix+".blockReason").String())
		if reason == "" {
			continue
		}
		if detail := strings.TrimSpace(gjson.GetBytes(payload, prefix+".blockReasonMessage").String()); detail != "" {
			return fmt.Sprintf("upstream blocked the prompt: %s - %s", reason, detail), true
		}
		return fmt.Sprintf("upstream blocked the prompt: %s", reason), true
	}
	return "", false
}

// geminiStreamHasFinishSignal reports whether a streaming payload carries a
// terminal finishReason or block reason, so a stream that closes without one
// is treated as truncated rather than completed.
func geminiStreamHasFinishSignal(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	for _, path := range []string{
		"candidates.#.finishReason",
		"response.candidates.#.finishReason",
		"promptFeedback.blockReason",
		"response.promptFeedback.blockReason",
	} {
		res := gjson.GetBytes(payload, path)
		if res.IsArray() {
			for _, item := range res.Array() {
				if strings.TrimSpace(item.String()) != "" {
					return true
				}
			}
		} else if res.Exists() && strings.TrimSpace(res.String()) != "" {
			return true
		}
	}
	return false
}

func (e *GeminiExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, bearer := geminiCreds(auth)

	from := opts.SourceFormat
	to := sdktranslator.FromString("gemini")
	translatedReq := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, false)

	translatedReq, err := thinking.ApplyThinking(translatedReq, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}

	translatedReq = fixGeminiImageAspectRatio(baseModel, translatedReq)
	respCtx := context.WithValue(ctx, "alt", opts.Alt)
	translatedReq, _ = sjson.DeleteBytes(translatedReq, "tools")
	translatedReq, _ = sjson.DeleteBytes(translatedReq, "generationConfig")
	translatedReq, _ = sjson.DeleteBytes(translatedReq, "safetySettings")
	translatedReq, _ = sjson.SetBytes(translatedReq, "model", baseModel)
	translatedReq = helps.EnsureGeminiLeadingUserContent(translatedReq, "contents")

	baseURL := resolveGeminiBaseURL(auth)
	url := fmt.Sprintf("%s/%s/models/%s:%s", baseURL, glAPIVersion, baseModel, "countTokens")

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	if apiKey != "" {
		headers.Set("x-goog-api-key", apiKey)
	} else {
		headers.Set("Authorization", "Bearer "+bearer)
	}
	tmpReq := &http.Request{Header: headers}
	applyGeminiHeaders(tmpReq, auth)
	headers = tmpReq.Header

	_, data, respHeaders, errDo := helps.DoJSON(ctx, e.cfg, helps.UpstreamRequest{
		Provider: e.Identifier(),
		Auth:     auth,
		Method:   http.MethodPost,
		URL:      url,
		Headers:  headers,
		Body:     translatedReq,
	})
	if errDo != nil {
		if ue, ok := errDo.(helps.UpstreamStatusError); ok {
			helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", ue.Code, helps.SummarizeErrorBody("application/json", []byte(ue.Msg)))
			return cliproxyexecutor.Response{}, statusErr{code: ue.Code, msg: ue.Msg}
		}
		return cliproxyexecutor.Response{}, errDo
	}

	count := gjson.GetBytes(data, "totalTokens").Int()
	translated := sdktranslator.TranslateTokenCount(respCtx, to, from, count, data)
	return cliproxyexecutor.Response{Payload: translated, Headers: respHeaders}, nil
}

// Refresh refreshes the authentication credentials (no-op for Gemini API key).
func (e *GeminiExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	return auth, nil
}

func geminiCreds(a *cliproxyauth.Auth) (apiKey, bearer string) {
	if a == nil {
		return "", ""
	}
	if a.Attributes != nil {
		if v := a.Attributes["api_key"]; v != "" {
			apiKey = v
		}
	}
	if a.Metadata != nil {
		// GeminiTokenStorage.Token is a map that may contain access_token
		if v, ok := a.Metadata["access_token"].(string); ok && v != "" {
			bearer = v
		}
		if token, ok := a.Metadata["token"].(map[string]any); ok && token != nil {
			if v, ok2 := token["access_token"].(string); ok2 && v != "" {
				bearer = v
			}
		}
	}
	return
}

func resolveGeminiBaseURL(auth *cliproxyauth.Auth) string {
	base := glEndpoint
	if auth != nil && auth.Attributes != nil {
		if custom := strings.TrimSpace(auth.Attributes["base_url"]); custom != "" {
			base = strings.TrimRight(custom, "/")
		}
	}
	if base == "" {
		return glEndpoint
	}
	return base
}

func (e *GeminiExecutor) resolveGeminiConfig(auth *cliproxyauth.Auth) *config.GeminiKey {
	if auth == nil || e.cfg == nil {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range e.cfg.GeminiKey {
		entry := &e.cfg.GeminiKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && attrBase != "" {
			if strings.EqualFold(cfgKey, attrKey) && strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range e.cfg.GeminiKey {
			entry := &e.cfg.GeminiKey[i]
			if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
				return entry
			}
		}
	}
	return nil
}

func applyGeminiHeaders(req *http.Request, auth *cliproxyauth.Auth) {
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
}

func capGeminiMaxOutputTokens(body []byte, modelName string) []byte {
	maxOut := gjson.GetBytes(body, "generationConfig.maxOutputTokens")
	if !maxOut.Exists() || maxOut.Type != gjson.Number {
		return body
	}
	modelInfo := registry.LookupModelInfo(modelName, "gemini")
	if modelInfo == nil {
		return body
	}
	limit := modelInfo.OutputTokenLimit
	if limit <= 0 {
		limit = modelInfo.MaxCompletionTokens
	}
	if limit <= 0 || maxOut.Int() <= int64(limit) {
		return body
	}
	body, _ = sjson.SetBytes(body, "generationConfig.maxOutputTokens", limit)
	return body
}

func fixGeminiImageAspectRatio(modelName string, rawJSON []byte) []byte {
	if modelName == "gemini-2.5-flash-image-preview" {
		aspectRatioResult := gjson.GetBytes(rawJSON, "generationConfig.imageConfig.aspectRatio")
		if aspectRatioResult.Exists() {
			contents := gjson.GetBytes(rawJSON, "contents")
			contentArray := contents.Array()
			if len(contentArray) > 0 {
				hasInlineData := false
			loopContent:
				for i := range contentArray {
					parts := contentArray[i].Get("parts").Array()
					for j := range parts {
						if parts[j].Get("inlineData").Exists() {
							hasInlineData = true
							break loopContent
						}
					}
				}

				if !hasInlineData {
					emptyImageBase64ed, _ := util.CreateWhiteImageBase64(aspectRatioResult.String())
					emptyImagePart := []byte(`{"inlineData":{"mime_type":"image/png","data":""}}`)
					emptyImagePart, _ = sjson.SetBytes(emptyImagePart, "inlineData.data", emptyImageBase64ed)
					newPartsJson := []byte(`[]`)
					newPartsJson, _ = sjson.SetRawBytes(newPartsJson, "-1", []byte(`{"text": "Based on the following requirements, create an image within the uploaded picture. The new content *MUST* completely cover the entire area of the original picture, maintaining its exact proportions, and *NO* blank areas should appear."}`))
					newPartsJson, _ = sjson.SetRawBytes(newPartsJson, "-1", emptyImagePart)

					parts := contentArray[0].Get("parts").Array()
					for j := range parts {
						newPartsJson, _ = sjson.SetRawBytes(newPartsJson, "-1", []byte(parts[j].Raw))
					}

					rawJSON, _ = sjson.SetRawBytes(rawJSON, "contents.0.parts", newPartsJson)
					rawJSON, _ = sjson.SetRawBytes(rawJSON, "generationConfig.responseModalities", []byte(`["IMAGE", "TEXT"]`))
				}
			}
			rawJSON, _ = sjson.DeleteBytes(rawJSON, "generationConfig.imageConfig")
		}
	}
	return rawJSON
}
