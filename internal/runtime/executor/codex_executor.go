package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	codexauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	internalcache "github.com/router-for-me/CLIProxyAPI/v7/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/tiktoken-go/tokenizer"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	codexUserAgent             = "codex_cli_rs/0.154.0 (Mac OS 26.3.1; arm64) iTerm.app/3.6.9"
	codexOriginator            = "codex_cli_rs"
	codexDefaultImageToolModel = "gpt-image-2"
	codexResponsesLiteHeader   = "X-OpenAI-Internal-Codex-Responses-Lite"
	codexResponsesLiteMetadata = "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite"
)

var dataTag = []byte("data:")

var getCodexReasoningReplayItemsRequired = internalcache.GetCodexReasoningReplayItemsRequired

const codexIncompleteStreamMessage = "stream error: stream disconnected before completion: stream closed before response.completed"

type codexIncompleteStreamError struct {
	statusErr
}

func newCodexIncompleteStreamError() codexIncompleteStreamError {
	return codexIncompleteStreamError{statusErr: statusErr{
		code: http.StatusRequestTimeout,
		msg:  codexIncompleteStreamMessage,
	}}
}

func (codexIncompleteStreamError) IsRequestScoped() bool {
	return true
}

type codexEmptyIncompleteStreamError struct {
	statusErr
}

func newCodexEmptyIncompleteStreamError() codexEmptyIncompleteStreamError {
	return codexEmptyIncompleteStreamError{statusErr: statusErr{
		code: http.StatusBadGateway,
		msg:  helps.CodexEmptyIncompleteStreamMessage,
	}}
}

func (codexEmptyIncompleteStreamError) IsRequestScoped() bool {
	return true
}

// Streamed Codex responses may emit response.output_item.done events while leaving
// response.completed.response.output empty. Keep the stream path aligned with the
// already-patched non-stream path by reconstructing response.output from those items.
func collectCodexOutputItemDone(eventData []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback *[][]byte) {
	itemResult := gjson.GetBytes(eventData, "item")
	if !itemResult.Exists() || itemResult.Type != gjson.JSON {
		return
	}
	outputIndexResult := gjson.GetBytes(eventData, "output_index")
	if outputIndexResult.Exists() {
		outputItemsByIndex[outputIndexResult.Int()] = []byte(itemResult.Raw)
		return
	}
	*outputItemsFallback = append(*outputItemsFallback, []byte(itemResult.Raw))
}

func hydrateCodexCompletedOutputItemIDs(eventData []byte, outputItems []gjson.Result, outputItemsByIndex map[int64][]byte) []byte {
	patchedData := eventData
	for outputIndex, outputItem := range outputItems {
		itemData := []byte(outputItem.Raw)
		itemID := gjson.GetBytes(itemData, "id")
		if itemID.Exists() && itemID.Type != gjson.Null && (itemID.Type != gjson.String || strings.TrimSpace(itemID.String()) != "") {
			continue
		}

		completedItem, ok := outputItemsByIndex[int64(outputIndex)]
		if !ok {
			continue
		}
		completedID := gjson.GetBytes(completedItem, "id")
		if completedID.Type != gjson.String || strings.TrimSpace(completedID.String()) == "" {
			continue
		}

		updatedData, errSet := sjson.SetRawBytes(patchedData, "response.output."+strconv.Itoa(outputIndex)+".id", []byte(completedID.Raw))
		if errSet != nil {
			continue
		}
		patchedData = updatedData
	}
	return patchedData
}

func patchCodexCompletedOutput(eventData []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) []byte {
	outputResult := gjson.GetBytes(eventData, "response.output")
	if outputResult.Exists() && outputResult.IsArray() && len(outputResult.Array()) > 0 {
		return hydrateCodexCompletedOutputItemIDs(eventData, outputResult.Array(), outputItemsByIndex)
	}

	shouldPatchOutput := (!outputResult.Exists() || !outputResult.IsArray() || len(outputResult.Array()) == 0) && (len(outputItemsByIndex) > 0 || len(outputItemsFallback) > 0)
	if !shouldPatchOutput {
		return eventData
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for idx := range outputItemsByIndex {
		indexes = append(indexes, idx)
	}
	sort.Slice(indexes, func(i, j int) bool {
		return indexes[i] < indexes[j]
	})

	items := make([][]byte, 0, len(outputItemsByIndex)+len(outputItemsFallback))
	for _, idx := range indexes {
		items = append(items, outputItemsByIndex[idx])
	}
	items = append(items, outputItemsFallback...)

	outputArray := []byte("[]")
	if len(items) > 0 {
		var buf bytes.Buffer
		totalLen := 2
		for _, item := range items {
			totalLen += len(item)
		}
		if len(items) > 1 {
			totalLen += len(items) - 1
		}
		buf.Grow(totalLen)
		buf.WriteByte('[')
		for i, item := range items {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(item)
		}
		buf.WriteByte(']')
		outputArray = buf.Bytes()
	}

	completedDataPatched, _ := sjson.SetRawBytes(eventData, "response.output", outputArray)
	return completedDataPatched
}

func codexTerminalFailureErr(eventData []byte) (statusErr, []byte, bool) {
	return codexTerminalFailureErrWithCooling(eventData, false)
}

func codexTerminalFailureErrWithCooling(eventData []byte, modelLevelCooling bool) (statusErr, []byte, bool) {
	body, ok := codexTerminalFailureBody(eventData)
	if !ok {
		return statusErr{}, nil, false
	}
	return newCodexStatusErrWithCooling(codexTerminalFailureStatus(body), body, modelLevelCooling), body, true
}

func codexTerminalFailureStatus(body []byte) int {
	for _, path := range []string{"error.status_code", "error.status"} {
		if status := int(gjson.GetBytes(body, path).Int()); status >= 400 && status <= 599 {
			return status
		}
	}

	errorType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.type").String()))
	errorCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.code").String()))
	switch {
	// Model not found must be classified before generic invalid request types so
	// the auth layer can cool down the model and rotate credentials (see dde250f1).
	case errorType == "not_found_error", errorCode == "not_found", errorCode == "model_not_found":
		return http.StatusNotFound
	case errorType == "invalid_request_error", errorType == "bad_request_error",
		errorCode == "context_length_exceeded", errorCode == "context_too_large",
		errorCode == "thinking_signature_invalid", errorCode == "previous_response_not_found":
		return http.StatusBadRequest
	case errorType == "authentication_error", errorCode == "invalid_api_key", errorCode == "unauthorized":
		return http.StatusUnauthorized
	case errorType == "permission_error", errorCode == "forbidden", errorCode == "permission_denied":
		return http.StatusForbidden
	case errorType == "rate_limit_error", errorType == "usage_limit_reached",
		errorCode == "rate_limit_exceeded", errorCode == "usage_limit_reached",
		errorCode == "subscription_sharing_usage_limit_exceeded":
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

func codexTerminalFailureBody(eventData []byte) ([]byte, bool) {
	root := gjson.ParseBytes(eventData)
	var upstreamError gjson.Result
	switch root.Get("type").String() {
	case "response.failed":
		upstreamError = root.Get("response.error")
		if !upstreamError.Exists() {
			upstreamError = root.Get("error")
		}
	case "error":
		upstreamError = root.Get("error")
	default:
		return nil, false
	}

	body := []byte(`{"error":{}}`)
	if upstreamError.IsObject() {
		body, _ = sjson.SetRawBytes(body, "error", []byte(upstreamError.Raw))
	} else if message := strings.TrimSpace(upstreamError.String()); message != "" {
		body, _ = sjson.SetBytes(body, "error.message", message)
	}
	if strings.TrimSpace(gjson.GetBytes(body, "error.message").String()) == "" {
		if message := strings.TrimSpace(root.Get("response.error.message").String()); message != "" {
			body, _ = sjson.SetBytes(body, "error.message", message)
		}
	}
	for _, field := range []struct {
		source string
		target string
	}{
		{source: "code", target: "error.code"},
		{source: "error_type", target: "error.type"},
		{source: "param", target: "error.param"},
	} {
		if gjson.GetBytes(body, field.target).Exists() {
			continue
		}
		if value := strings.TrimSpace(root.Get(field.source).String()); value != "" {
			body, _ = sjson.SetBytes(body, field.target, value)
		}
	}
	if strings.TrimSpace(gjson.GetBytes(body, "error.message").String()) == "" {
		message := strings.TrimSpace(root.Get("message").String())
		if message == "" {
			message = strings.TrimSpace(gjson.GetBytes(body, "error.code").String())
		}
		if message == "" {
			message = strings.TrimSpace(gjson.GetBytes(body, "error.type").String())
		}
		if message == "" {
			message = "upstream stream failed without error details"
		}
		body, _ = sjson.SetBytes(body, "error.message", message)
	}
	if seq := gjson.GetBytes(eventData, "sequence_number"); seq.Exists() {
		body, _ = sjson.SetBytes(body, "sequence_number", seq.Int())
	}
	return body, true
}

// CodexExecutor is a stateless executor for Codex (OpenAI Responses API entrypoint).
// If api_key is unavailable on auth, it falls back to legacy via ClientAdapter.
type CodexExecutor struct {
	cfg *config.Config
}

func NewCodexExecutor(cfg *config.Config) *CodexExecutor { return &CodexExecutor{cfg: cfg} }

func (e *CodexExecutor) Identifier() string { return "codex" }

// PrepareRequest injects Codex credentials into the outgoing HTTP request.
func (e *CodexExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, _ := codexCreds(auth)
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects Codex credentials into the request and executes it.
func (e *CodexExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("codex executor: request is nil")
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

func unsupportedCodexVideoPartError(from sdktranslator.Format, payload []byte) error {
	if from != sdktranslator.FormatOpenAI {
		return nil
	}
	if helps.ContainsChatVideoURLPart(payload) {
		return statusErr{
			code:          http.StatusBadRequest,
			msg:           "upstream error: unsupported content part: video_url",
			requestScoped: true,
		}
	}
	return nil
}

func (e *CodexExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if opts.Alt == "responses/compact" {
		return e.executeCompact(ctx, auth, req, opts)
	}
	if isCodexOpenAIImageRequest(opts) {
		return e.executeOpenAIImage(ctx, auth, req, opts)
	}
	if errVideo := unsupportedCodexVideoPartError(opts.SourceFormat, req.Payload); errVideo != nil {
		return resp, errVideo
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, baseURL := codexCreds(auth)
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	to := sdktranslator.FromString("codex")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := e.resolveCodexModelIsCompat(auth, req, baseModel)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayload, false)
	body := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, false)

	body, err = thinking.ApplyThinking(body, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return resp, err
	}

	// Raise below-minimum budgets before payload rules so user overrides stay final.
	body = normalizeCodexOutputBudget(body)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequestForExecutor(e.cfg, e.Identifier(), baseModel, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)
	if shouldNormalizeCodexInputAudioToDataURL(baseURL) {
		body = helps.NormalizeCodexInputAudio(body)
	}
	body, _ = sjson.SetBytes(body, "model", baseModel)
	body, _ = sjson.SetBytes(body, "stream", true)
	body, _ = sjson.DeleteBytes(body, "previous_response_id")
	body, _ = sjson.DeleteBytes(body, "prompt_cache_retention")
	body, _ = sjson.DeleteBytes(body, "safety_identifier")
	body, _ = sjson.DeleteBytes(body, "stream_options")
	body = ensureWebSearchToolForHistory(body, opts.Headers)
	body = normalizeCodexInstructions(body)
	if shouldInjectCodexImageGeneration(e.cfg, auth) {
		body = ensureImageGenerationTool(body, baseModel, auth, opts.Headers)
	}
	body = normalizeCodexParallelToolCalls(body, opts.Headers)
	body = helps.NormalizeCodexToolSchemas(body)
	body, replayScope, err := applyCodexReasoningReplayCache(ctx, from, req, opts, body)
	if err != nil {
		return resp, err
	}
	body = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURL(ctx, e.Identifier(), body, isCompat, targetModel, baseURL)

	url := helps.JoinBaseURL(baseURL, "/responses")
	httpReq, body, err := e.cacheHelper(ctx, from, url, req, body, isCompat)
	if err != nil {
		return resp, err
	}
	applyCodexHeaders(httpReq, auth, apiKey, true, e.cfg)
	applyCodexRoutingHint(ctx, httpReq.Header, auth, baseModel, body, opts.Headers)
	applyModelHeaderOverrides(httpReq.Header, baseModel)
	_, data, respHeaders, errDo := helps.DoJSON(ctx, e.cfg, helps.UpstreamRequest{
		Provider: e.Identifier(),
		Auth:     auth,
		Method:   http.MethodPost,
		URL:      url,
		Headers:  httpReq.Header,
		Body:     body,
	})
	if errDo != nil {
		if ue, ok := errDo.(helps.UpstreamStatusError); ok {
			return resp, newCodexStatusErrWithCooling(ue.Code, []byte(ue.Msg), e.modelLevelCooling())
		}
		return resp, errDo
	}
	_ = respHeaders

	lines := bytes.Split(data, []byte("\n"))
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	sawOutputDelta := false
	for _, line := range lines {
		if !bytes.HasPrefix(line, dataTag) {
			continue
		}

		eventData := bytes.TrimSpace(line[5:])
		reporter.ObserveCodexResponseModel(eventData)
		eventType := gjson.GetBytes(eventData, "type").String()

		if helps.HasMeaningfulCodexOutputDelta(eventData) {
			sawOutputDelta = true
		}

		if eventType == "response.output_item.done" {
			itemResult := gjson.GetBytes(eventData, "item")
			if !itemResult.Exists() || itemResult.Type != gjson.JSON {
				continue
			}
			outputIndexResult := gjson.GetBytes(eventData, "output_index")
			if outputIndexResult.Exists() {
				outputItemsByIndex[outputIndexResult.Int()] = []byte(itemResult.Raw)
			} else {
				outputItemsFallback = append(outputItemsFallback, []byte(itemResult.Raw))
			}
			continue
		}

		if terminalErr, _, ok := codexTerminalFailureErr(eventData); ok {
			clearCodexReasoningReplayOnInvalidSignature(replayScope, eventData)
			err = terminalErr
			return resp, err
		}
		if eventType != "response.completed" && eventType != "response.incomplete" {
			continue
		}

		if helps.IsCodexTerminalEmptyIncomplete(eventData, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
			err = newCodexEmptyIncompleteStreamError()
			return resp, err
		}

		if detail, ok := helps.ParseCodexUsage(eventData); ok {
			reporter.Publish(ctx, detail)
		}
		publishCodexImageToolUsage(ctx, reporter, body, eventData)
		reporter.EnsurePublished(ctx)

		completedData := patchCodexCompletedOutput(eventData, outputItemsByIndex, outputItemsFallback)
		if eventType == "response.completed" {
			cacheCodexReasoningReplayFromCompleted(replayScope, completedData)
		}

		var param any
		out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, originalPayload, body, completedData, &param)
		resp = cliproxyexecutor.Response{Payload: out, Headers: respHeaders}
		return resp, nil
	}
	err = newCodexIncompleteStreamError()
	return resp, err
}

func (e *CodexExecutor) executeCompact(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, baseURL := codexCreds(auth)
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	to := sdktranslator.FromString("openai-response")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := e.resolveCodexModelIsCompat(auth, req, baseModel)
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayload, false)
	body := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, false)

	body, err = thinking.ApplyThinking(body, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return resp, err
	}

	// Raise below-minimum budgets before payload rules so user overrides stay final.
	body = normalizeCodexOutputBudget(body)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequestForExecutor(e.cfg, e.Identifier(), baseModel, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)
	if shouldNormalizeCodexInputAudioToDataURL(baseURL) {
		body = helps.NormalizeCodexInputAudio(body)
	}
	body, _ = sjson.SetBytes(body, "model", baseModel)
	body, _ = sjson.DeleteBytes(body, "stream")
	body = normalizeCodexInstructions(body)
	// Compact requests should not inject image_generation tools; keep the body
	// focused on history + compaction_trigger.
	body = ensureWebSearchToolForHistory(body, opts.Headers)
	body = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURL(ctx, e.Identifier(), body, isCompat, resolveResponsesSignatureTargetModel(baseModel, req, opts), baseURL)
	body = normalizeCodexParallelToolCalls(body, opts.Headers)
	body = helps.NormalizeCodexToolSchemas(body)

	url := helps.JoinBaseURL(baseURL, "/responses/compact")
	httpReq, body, err := e.cacheHelper(ctx, from, url, req, body, isCompat)
	if err != nil {
		return resp, err
	}
	applyCodexHeaders(httpReq, auth, apiKey, false, e.cfg)
	applyCodexRoutingHint(ctx, httpReq.Header, auth, baseModel, body, opts.Headers)
	applyModelHeaderOverrides(httpReq.Header, baseModel)
	_, data, respHeaders, errDo := helps.DoJSON(ctx, e.cfg, helps.UpstreamRequest{
		Provider: e.Identifier(),
		Auth:     auth,
		Method:   http.MethodPost,
		URL:      url,
		Headers:  httpReq.Header,
		Body:     body,
	})
	if errDo != nil {
		if ue, ok := errDo.(helps.UpstreamStatusError); ok {
			return resp, newCodexStatusErrWithCooling(ue.Code, []byte(ue.Msg), e.modelLevelCooling())
		}
		return resp, errDo
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(data))
	reporter.EnsurePublished(ctx)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, originalPayload, body, data, &param)
	resp = cliproxyexecutor.Response{Payload: out, Headers: respHeaders}
	return resp, nil
}

func (e *CodexExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}
	if isCodexOpenAIImageRequest(opts) {
		return e.executeOpenAIImageStream(ctx, auth, req, opts)
	}
	if errVideo := unsupportedCodexVideoPartError(opts.SourceFormat, req.Payload); errVideo != nil {
		return nil, errVideo
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, baseURL := codexCreds(auth)
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	to := sdktranslator.FromString("codex")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := e.resolveCodexModelIsCompat(auth, req, baseModel)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayload, true)
	body := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, true)

	body, err = thinking.ApplyThinking(body, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return nil, err
	}

	// Raise below-minimum budgets before payload rules so user overrides stay final.
	body = normalizeCodexOutputBudget(body)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequestForExecutor(e.cfg, e.Identifier(), baseModel, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)
	if shouldNormalizeCodexInputAudioToDataURL(baseURL) {
		body = helps.NormalizeCodexInputAudio(body)
	}
	body, _ = sjson.DeleteBytes(body, "previous_response_id")
	body, _ = sjson.DeleteBytes(body, "prompt_cache_retention")
	body, _ = sjson.DeleteBytes(body, "safety_identifier")
	body, _ = sjson.DeleteBytes(body, "stream_options")
	body, _ = sjson.SetBytes(body, "model", baseModel)
	body = ensureWebSearchToolForHistory(body, opts.Headers)
	body = normalizeCodexInstructions(body)
	if shouldInjectCodexImageGeneration(e.cfg, auth) {
		body = ensureImageGenerationTool(body, baseModel, auth, opts.Headers)
	}
	body = normalizeCodexParallelToolCalls(body, opts.Headers)
	body = helps.NormalizeCodexToolSchemas(body)
	body, replayScope, err := applyCodexReasoningReplayCache(ctx, from, req, opts, body)
	if err != nil {
		return nil, err
	}
	body = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURL(ctx, e.Identifier(), body, isCompat, targetModel, baseURL)

	url := helps.JoinBaseURL(baseURL, "/responses")
	httpReq, body, err := e.cacheHelper(ctx, from, url, req, body, isCompat)
	if err != nil {
		return nil, err
	}
	applyCodexHeaders(httpReq, auth, apiKey, true, e.cfg)
	applyCodexRoutingHint(ctx, httpReq.Header, auth, baseModel, body, opts.Headers)
	applyModelHeaderOverrides(httpReq.Header, baseModel)
	httpResp, errDo := helps.DoStream(ctx, e.cfg, helps.UpstreamRequest{
		Provider: e.Identifier(),
		Auth:     auth,
		Method:   http.MethodPost,
		URL:      url,
		Headers:  httpReq.Header,
		Body:     body,
	})
	if errDo != nil {
		if ue, ok := errDo.(helps.UpstreamStatusError); ok {
			return nil, newCodexStatusErrWithCooling(ue.Code, []byte(ue.Msg), e.modelLevelCooling())
		}
		return nil, errDo
	}
	out := make(chan cliproxyexecutor.StreamChunk, 16)
	go func() {
		defer close(out)
		defer helps.CloseResponseBody(e.Identifier(), httpResp.Body)
		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), streamScannerBuffer)
		var param any
		outputItemsByIndex := make(map[int64][]byte)
		var outputItemsFallback [][]byte
		sawOutputDelta := false
		buffering := e.cfg != nil && e.cfg.Streaming.CodexStreamBootstrapBuffering
		streamStarted := !buffering
		bufferedChunks := make([]cliproxyexecutor.StreamChunk, 0, codexBootstrapMaxBufferedEvents)
		// emittedCount tracks non-empty payload chunks actually handed to the downstream
		// channel (flushed bootstrap frames included). When the upstream stream closes
		// before the first payload, the attempt is reported as Bad Gateway and the stream
		// ends without an error chunk so the conductor observes an empty committed stream
		// and fails over to the next credential instead of blaming the well-formed request.
		emittedCount := 0
		flushBuffered := func() bool {
			for _, pending := range bufferedChunks {
				select {
				case out <- pending:
					if len(pending.Payload) > 0 {
						emittedCount++
					}
				case <-ctx.Done():
					return false
				}
			}
			bufferedChunks = nil
			return true
		}
		for scanner.Scan() {
			line := scanner.Bytes()
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			translatedLine := bytes.Clone(line)
			terminalSuccess := false
			handshake := !bytes.HasPrefix(line, dataTag)

			if bytes.HasPrefix(line, dataTag) {
				data := bytes.TrimSpace(line[5:])
				reporter.ObserveCodexResponseModel(data)
				eventType := gjson.GetBytes(data, "type").String()
				handshake = isCodexHandshakeMetadataEvent(eventType)
				if terminalErr, terminalBody, ok := codexTerminalFailureErr(data); ok {
					if buffering && !streamStarted && isCodexOverloadBootstrapFailure(terminalBody) {
						terminalErr = newCodexStatusErr(http.StatusServiceUnavailable, terminalBody)
					}
					clearCodexReasoningReplayOnInvalidSignature(replayScope, data)
					helps.RecordAPIResponseError(ctx, e.cfg, terminalErr)
					reporter.PublishFailure(ctx, terminalErr)
					if buffering && !streamStarted && !isCodexOverloadBootstrapFailure(terminalBody) {
						streamStarted = true
						if !flushBuffered() {
							return
						}
					}
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: terminalErr}:
					case <-ctx.Done():
					}
					return
				}
				if helps.HasMeaningfulCodexOutputDelta(data) {
					sawOutputDelta = true
				}
				if helps.IsCodexTerminalEmptyIncomplete(data, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
					streamErr := newCodexEmptyIncompleteStreamError()
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					reporter.PublishFailure(ctx, streamErr)
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
					case <-ctx.Done():
					}
					return
				}
				switch eventType {
				case "response.output_item.done":
					collectCodexOutputItemDone(data, outputItemsByIndex, &outputItemsFallback)
				case "response.completed", "response.incomplete":
					terminalSuccess = true
					if detail, ok := helps.ParseCodexUsage(data); ok {
						reporter.Publish(ctx, detail)
					}
					publishCodexImageToolUsage(ctx, reporter, body, data)
					data = patchCodexCompletedOutput(data, outputItemsByIndex, outputItemsFallback)
					if eventType == "response.completed" {
						cacheCodexReasoningReplayFromCompleted(replayScope, data)
					}
					translatedLine = append([]byte("data: "), data...)
				}
			}

			chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, originalPayload, body, translatedLine, &param)
			if buffering && !streamStarted {
				if handshake {
					for i := range chunks {
						if len(bufferedChunks) < codexBootstrapMaxBufferedEvents {
							bufferedChunks = append(bufferedChunks, cliproxyexecutor.StreamChunk{Payload: chunks[i]})
						}
					}
					if len(bufferedChunks) < codexBootstrapMaxBufferedEvents {
						continue
					}
				}
				streamStarted = true
				if !flushBuffered() {
					return
				}
			}
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
					if len(chunks[i]) > 0 {
						emittedCount++
					}
				case <-ctx.Done():
					return
				}
			}
			if terminalSuccess {
				reporter.EnsurePublished(ctx)
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		if errScan := scanner.Err(); errScan != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
		}
		if emittedCount == 0 && len(bufferedChunks) == 0 {
			// Upstream closed the stream (headers only) before emitting any payload.
			// Surface a Bad Gateway failure for this credential and end the stream
			// without an error chunk so the conductor treats it as an empty committed
			// stream and fails over to the next credential (upstream 9e71c20d, #6247).
			emptyErr := statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before first payload"}
			helps.RecordAPIResponseError(ctx, e.cfg, emptyErr)
			reporter.PublishFailure(ctx, emptyErr)
			return
		}
		streamErr := newCodexIncompleteStreamError()
		helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
		reporter.PublishFailure(ctx, streamErr)
		// Flush buffered bootstrap chunks before sending the error chunk
		// to maintain a consistent stream sequence for the client.
		if buffering && !streamStarted {
			streamStarted = true
			if !flushBuffered() {
				return
			}
		}
		select {
		case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
		case <-ctx.Done():
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func translateCodexRequestPair(from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool) ([]byte, []byte) {
	translated := sdktranslator.TranslateRequest(from, to, model, payload, stream)
	if bytes.Equal(originalPayload, payload) {
		return translated, translated
	}
	originalTranslated := sdktranslator.TranslateRequest(from, to, model, originalPayload, stream)
	return originalTranslated, translated
}

// codexMinOutputTokens is the smallest integer max_output_tokens value the ChatGPT
// Codex backend accepts; smaller integers are rejected with invalid_request_error.
const codexMinOutputTokens = 16

// normalizeCodexOutputBudget raises small positive integer output budgets to the
// Codex minimum. It judges the translated payload (max_output_tokens) rather than
// the client payload so every source format and budget field (max_tokens,
// max_completion_tokens, generation_config, ...) is covered uniformly. Budgets that
// are missing, non-numeric, non-integral, or <= 0 are left untouched for the
// upstream to reject. Callers run this before user payload rules so overrides and
// filters stay final.
func normalizeCodexOutputBudget(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	translated := gjson.GetBytes(body, "max_output_tokens")
	if translated.Type != gjson.Number {
		return body
	}
	tokens, errParse := strconv.ParseFloat(translated.Raw, 64)
	if errParse != nil || tokens < 1 || tokens >= codexMinOutputTokens || tokens != math.Trunc(tokens) {
		return body
	}
	updated, errSet := sjson.SetBytes(body, "max_output_tokens", codexMinOutputTokens)
	if errSet != nil {
		return body
	}
	return updated
}

func (e *CodexExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	from := opts.SourceFormat
	to := sdktranslator.FromString("codex")
	body := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, false)

	body, err := thinking.ApplyThinking(body, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}

	body, _ = sjson.SetBytes(body, "model", baseModel)
	body, _ = sjson.DeleteBytes(body, "previous_response_id")
	body, _ = sjson.DeleteBytes(body, "prompt_cache_retention")
	body, _ = sjson.DeleteBytes(body, "safety_identifier")
	body, _ = sjson.DeleteBytes(body, "stream_options")
	body, _ = sjson.SetBytes(body, "stream", false)
	body = normalizeCodexInstructions(body)

	enc, err := tokenizerForCodexModel(baseModel)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("codex executor: tokenizer init failed: %w", err)
	}

	count, err := countCodexInputTokens(enc, body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("codex executor: token counting failed: %w", err)
	}

	usageJSON := fmt.Sprintf(`{"response":{"usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}}`, count, count)
	translated := sdktranslator.TranslateTokenCount(ctx, to, from, count, []byte(usageJSON))
	return cliproxyexecutor.Response{Payload: translated}, nil
}

func tokenizerForCodexModel(model string) (tokenizer.Codec, error) {
	sanitized := strings.ToLower(strings.TrimSpace(model))
	switch {
	case sanitized == "":
		return tokenizer.Get(tokenizer.Cl100kBase)
	case strings.HasPrefix(sanitized, "gpt-5"):
		return tokenizer.ForModel(tokenizer.GPT5)
	case strings.HasPrefix(sanitized, "gpt-4.1"):
		return tokenizer.ForModel(tokenizer.GPT41)
	case strings.HasPrefix(sanitized, "gpt-4o"):
		return tokenizer.ForModel(tokenizer.GPT4o)
	case strings.HasPrefix(sanitized, "gpt-4"):
		return tokenizer.ForModel(tokenizer.GPT4)
	case strings.HasPrefix(sanitized, "gpt-3.5"), strings.HasPrefix(sanitized, "gpt-3"):
		return tokenizer.ForModel(tokenizer.GPT35Turbo)
	default:
		return tokenizer.Get(tokenizer.Cl100kBase)
	}
}

func countCodexInputTokens(enc tokenizer.Codec, body []byte) (int64, error) {
	if enc == nil {
		return 0, fmt.Errorf("encoder is nil")
	}
	if len(body) == 0 {
		return 0, nil
	}

	root := gjson.ParseBytes(body)
	var segments []string

	if inst := strings.TrimSpace(root.Get("instructions").String()); inst != "" {
		segments = append(segments, inst)
	}

	inputItems := root.Get("input")
	if inputItems.IsArray() {
		arr := inputItems.Array()
		for i := range arr {
			item := arr[i]
			switch item.Get("type").String() {
			case "message":
				content := item.Get("content")
				if content.IsArray() {
					parts := content.Array()
					for j := range parts {
						part := parts[j]
						if text := strings.TrimSpace(part.Get("text").String()); text != "" {
							segments = append(segments, text)
						}
					}
				}
			case "function_call":
				if name := strings.TrimSpace(item.Get("name").String()); name != "" {
					segments = append(segments, name)
				}
				if args := strings.TrimSpace(item.Get("arguments").String()); args != "" {
					segments = append(segments, args)
				}
			case "function_call_output":
				if out := strings.TrimSpace(item.Get("output").String()); out != "" {
					segments = append(segments, out)
				}
			default:
				if text := strings.TrimSpace(item.Get("text").String()); text != "" {
					segments = append(segments, text)
				}
			}
		}
	}

	tools := root.Get("tools")
	if tools.IsArray() {
		tarr := tools.Array()
		for i := range tarr {
			tool := tarr[i]
			if name := strings.TrimSpace(tool.Get("name").String()); name != "" {
				segments = append(segments, name)
			}
			if desc := strings.TrimSpace(tool.Get("description").String()); desc != "" {
				segments = append(segments, desc)
			}
			if params := tool.Get("parameters"); params.Exists() {
				val := params.Raw
				if params.Type == gjson.String {
					val = params.String()
				}
				if trimmed := strings.TrimSpace(val); trimmed != "" {
					segments = append(segments, trimmed)
				}
			}
		}
	}

	textFormat := root.Get("text.format")
	if textFormat.Exists() {
		if name := strings.TrimSpace(textFormat.Get("name").String()); name != "" {
			segments = append(segments, name)
		}
		if schema := textFormat.Get("schema"); schema.Exists() {
			val := schema.Raw
			if schema.Type == gjson.String {
				val = schema.String()
			}
			if trimmed := strings.TrimSpace(val); trimmed != "" {
				segments = append(segments, trimmed)
			}
		}
	}

	text := strings.Join(segments, "\n")
	if text == "" {
		return 0, nil
	}

	count, err := enc.Count(text)
	if err != nil {
		return 0, err
	}
	return int64(count), nil
}

func (e *CodexExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("codex executor: refresh called")
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, statusErr{code: 500, msg: "codex executor: auth is nil"}
	}
	var refreshToken string
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["refresh_token"].(string); ok && v != "" {
			refreshToken = v
		}
	}
	if refreshToken == "" {
		return auth, nil
	}
	svc := codexauth.NewCodexAuthWithProxyURL(e.cfg, auth.ProxyURL)
	td, err := svc.RefreshTokensWithRetry(ctx, refreshToken, 3)
	if err != nil {
		return nil, err
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["id_token"] = td.IDToken
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.AccountID != "" {
		auth.Metadata["account_id"] = td.AccountID
	}
	auth.Metadata["email"] = td.Email
	// Use unified key in files
	auth.Metadata["expired"] = td.Expire
	auth.Metadata["type"] = "codex"
	now := time.Now().Format(time.RFC3339)
	auth.Metadata["last_refresh"] = now

	// Persist the subscription plan type so failover/cooling decisions that read the
	// attribute keep working after a token refresh (upstream 59baf731).
	planType := strings.TrimSpace(td.PlanType)
	if planType == "" && td.IDToken != "" {
		if claims, errParse := codexauth.ParseJWTToken(td.IDToken); errParse == nil && claims != nil {
			planType = claims.GetPlanType()
		}
	}
	if planType == "" {
		planType = codexauth.DefaultPlanType
	}
	auth.Metadata["plan_type"] = planType
	clonedAttributes := make(map[string]string, len(auth.Attributes)+1)
	for k, v := range auth.Attributes {
		clonedAttributes[k] = v
	}
	clonedAttributes["plan_type"] = planType
	auth.Attributes = clonedAttributes
	if storage, ok := auth.Storage.(*codexauth.CodexTokenStorage); ok && storage != nil {
		// Refresh against a cloned storage snapshot so the caller's original
		// storage object is never mutated in place.
		clonedStorage := *storage
		svc.UpdateTokenStorage(&clonedStorage, td)
		clonedStorage.PlanType = planType
		auth.Storage = &clonedStorage
	}
	return auth, nil
}

func (e *CodexExecutor) cacheHelper(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, rawJSON []byte, isCompat bool) (*http.Request, []byte, error) {
	var cache helps.CodexCache
	if from == "claude" {
		modelName := strings.TrimSpace(gjson.GetBytes(rawJSON, "model").String())
		if modelName == "" {
			modelName = thinking.ParseSuffix(req.Model).ModelName
		}
		if cached, ok, errCache := helps.ClaudeCodePromptCache(ctx, modelName, req.Payload, reqToHeaders(ctx)); errCache != nil {
			return nil, nil, errCache
		} else if ok {
			cache = cached
		} else {
			// Fallback for Claude clients that only provide metadata.user_id continuity.
			userIDResult := gjson.GetBytes(req.Payload, "metadata.user_id")
			if userIDResult.Exists() {
				key := fmt.Sprintf("%s-%s", req.Model, userIDResult.String())
				var okCache bool
				if cache, okCache = helps.GetCodexCache(key); !okCache {
					cache = helps.CodexCache{
						ID:     uuid.New().String(),
						Expire: time.Now().Add(1 * time.Hour),
					}
					helps.SetCodexCache(key, cache)
				}
			}
		}
	} else if from == "openai-response" {
		promptCacheKey := gjson.GetBytes(req.Payload, "prompt_cache_key")
		if promptCacheKey.Exists() {
			cache.ID = promptCacheKey.String()
		}
	} else if from == "openai" {
		if apiKey := strings.TrimSpace(helps.APIKeyFromContext(ctx)); apiKey != "" {
			cache.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:"+apiKey)).String()
		}
	}

	if cache.ID != "" {
		rawJSON, _ = sjson.SetBytes(rawJSON, "prompt_cache_key", cache.ID)
	}
	rawJSON = helps.SanitizeCodexInputItemIDsWithCompat(rawJSON, isCompat)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawJSON))
	if err != nil {
		return nil, nil, err
	}
	if cache.ID != "" {
		httpReq.Header.Set("Session_id", cache.ID)
	}
	return httpReq, rawJSON, nil
}

func applyCodexHeaders(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)

	var ginHeaders http.Header
	if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		ginHeaders = ginCtx.Request.Header
	}

	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Beta-Features", "")
	ensureMultiValueHeader(r.Header, ginHeaders, "X-Codex-Exclude")
	ensureMultiValueHeader(r.Header, ginHeaders, "X-Codex-Exclude-Stream-Fields")
	misc.EnsureHeader(r.Header, ginHeaders, "Version", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-Metadata", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-State", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Client-Request-Id", "")
	cfgUserAgent, _ := codexHeaderDefaults(cfg, auth)
	ensureHeaderWithConfigPrecedence(r.Header, ginHeaders, "User-Agent", cfgUserAgent, codexUserAgent)

	if strings.Contains(r.Header.Get("User-Agent"), "Mac OS") {
		misc.EnsureHeader(r.Header, ginHeaders, "Session_id", uuid.NewString())
	}

	if stream {
		r.Header.Set("Accept", "text/event-stream")
	} else {
		r.Header.Set("Accept", "application/json")
	}
	r.Header.Set("Connection", "Keep-Alive")

	isAPIKey := false
	if auth != nil && auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["api_key"]); v != "" {
			isAPIKey = true
		}
	}
	if originator := strings.TrimSpace(ginHeaders.Get("Originator")); originator != "" {
		r.Header.Set("Originator", originator)
	} else if !isAPIKey {
		r.Header.Set("Originator", codexOriginator)
	}
	if !isAPIKey {
		if auth != nil && auth.Metadata != nil {
			if accountID, ok := auth.Metadata["account_id"].(string); ok {
				r.Header.Set("Chatgpt-Account-Id", accountID)
			}
		}
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(r, attrs)
}

func codexSessionHeaderValue(headers http.Header) string {
	if headers == nil {
		return ""
	}
	for key, values := range headers {
		if !strings.EqualFold(key, "Session_id") && !strings.EqualFold(key, "Session-Id") {
			continue
		}
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
	}
	return ""
}

func applyModelHeaderOverrides(headers http.Header, modelName string) {
	if headers == nil {
		return
	}
	overrides := registry.ModelOverrideHeaders(modelName)
	if len(overrides) == 0 {
		return
	}
	for key, value := range overrides {
		headers.Set(key, value)
	}
	if strings.Contains(headers.Get("User-Agent"), "Mac OS") && codexSessionHeaderValue(headers) == "" {
		headers.Set("Session_id", uuid.NewString())
	}
}

const codexRoutingHintHeader = "X-Codex-Routing-Hint"

// applyCodexRoutingHint sends the routing hint native Codex attaches to every
// ChatGPT-backend Responses request: "model=<slug>" plus ";tier=<service_tier>"
// when the body requests a tier (openai/codex rust-v0.155.0,
// codex-rs/core/src/client.rs build_routing_hint_header). Without it, a
// translated request carries service_tier=priority only in the body. Whether
// the backend needs the header to grant priority is undocumented.
//
// The model is the resolved model written to the upstream body, while the tier
// is read from the final body so payload rules cannot make the hint stale. A
// hint forwarded by a native client names its original model and is replaced.
// Operator configuration keeps precedence: when an auth "header:" rule for the
// hint resolves to a value (static, or a "$Header" reference the request
// carries), that value is sent, and callers apply models.json override_header
// afterwards. A rule that resolves to nothing falls back to the derived hint.
// API-key requests are not touched, matching native Codex, which sends no hint
// to API-key providers.
func applyCodexRoutingHint(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, baseModel string, upstreamBody []byte, clientHeaders http.Header) {
	if codexAuthUsesAPIKey(auth) {
		return
	}
	deleteHeaderCaseInsensitive(headers, codexRoutingHintHeader)
	if operatorHint := codexOperatorHeaderValue(ctx, auth, clientHeaders, codexRoutingHintHeader); operatorHint != "" {
		headers.Set(codexRoutingHintHeader, operatorHint)
		return
	}
	model := strings.TrimSpace(baseModel)
	if model == "" {
		return
	}
	hint := "model=" + model
	if tier := gjson.GetBytes(upstreamBody, "service_tier"); tier.Type == gjson.String {
		if value := strings.TrimSpace(tier.String()); value != "" {
			hint += ";tier=" + value
		}
	}
	headers.Set(codexRoutingHintHeader, hint)
}

// codexOperatorHeaderValue returns the value the auth's "header:" rules
// resolve to for name, using the same resolver that applied them to the
// request, so dynamic references that resolve to nothing report "".
func codexOperatorHeaderValue(ctx context.Context, auth *cliproxyauth.Auth, clientHeaders http.Header, name string) string {
	if auth == nil || len(auth.Attributes) == 0 {
		return ""
	}
	resolved := (&http.Request{Header: http.Header{}}).WithContext(ctx)
	util.ApplyCustomHeadersFromAttrs(resolved, auth.Attributes, clientHeaders)
	return strings.TrimSpace(resolved.Header.Get(name))
}

func newCodexStatusErr(statusCode int, body []byte) statusErr {
	return newCodexStatusErrWithCooling(statusCode, body, false)
}

func newCodexStatusErrWithCooling(statusCode int, body []byte, modelLevelCooling bool) statusErr {
	return newCodexStatusErrWithHeadersAndCooling(statusCode, nil, body, modelLevelCooling)
}

func newCodexStatusErrWithHeadersAndCooling(statusCode int, headers http.Header, body []byte, modelLevelCooling bool) statusErr {
	errCode := statusCode
	isUsageLimit, isAccountQuota, credentialScoped, transientCapacity := codexQuotaErrorScope(body, modelLevelCooling)
	if transientCapacity || isUsageLimit || isAccountQuota {
		errCode = http.StatusTooManyRequests
	}
	body = classifyCodexStatusError(errCode, body)
	err := statusErr{code: errCode, msg: string(body), credentialScoped: credentialScoped, transientRateLimit: transientCapacity && errCode == http.StatusTooManyRequests}
	// A usage_limit_reached body reset describes quota recovery and wins over
	// the generic Retry-After header. Every other 429 honours the upstream
	// header so per-turn admission limits cool until their real deadline.
	if retryAfter := parseCodexRetryAfter(errCode, body, time.Now()); retryAfter != nil {
		err.retryAfter = retryAfter
	} else if errCode == http.StatusTooManyRequests {
		if retryAfter := parseRetryAfterHeader(headers, time.Now()); retryAfter != nil {
			err.retryAfter = retryAfter
		}
	}
	return err
}

// modelLevelCooling reports whether usage_limit_reached quota cooldowns should be
// scoped to the requested model instead of the entire credential.
func (e *CodexExecutor) modelLevelCooling() bool {
	if e == nil || e.cfg == nil {
		return false
	}
	return e.cfg.CodexModelLevelCooling
}

func classifyCodexStatusError(statusCode int, body []byte) []byte {
	code, errType, ok := codexStatusErrorClassification(statusCode, body)
	if !ok {
		return body
	}
	message := gjson.GetBytes(body, "error.message").String()
	if message == "" {
		message = gjson.GetBytes(body, "message").String()
	}
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	if message == "" {
		message = http.StatusText(statusCode)
	}
	out := []byte(`{"error":{}}`)
	out, _ = sjson.SetBytes(out, "error.message", message)
	out, _ = sjson.SetBytes(out, "error.type", errType)
	out, _ = sjson.SetBytes(out, "error.code", code)
	return out
}

func codexStatusErrorClassification(statusCode int, body []byte) (code string, errType string, ok bool) {
	errorMessage := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.message").String()))
	if errorMessage == "" {
		errorMessage = strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "message").String()))
	}
	lower := strings.ToLower(strings.TrimSpace(string(body)))
	upstreamCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.code").String()))
	upstreamType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.type").String()))
	isInvalidRequest := upstreamType == "" || upstreamType == "invalid_request_error"

	switch {
	case statusCode == http.StatusRequestEntityTooLarge || upstreamCode == "context_length_exceeded" || upstreamCode == "context_too_large" || isInvalidRequest && (strings.Contains(errorMessage, "context length") || strings.Contains(errorMessage, "context_length") || strings.Contains(errorMessage, "maximum context") || strings.Contains(errorMessage, "too many tokens")):
		return "context_too_large", "invalid_request_error", true
	case strings.Contains(lower, "invalid signature in thinking block") || strings.Contains(lower, "invalid_encrypted_content"):
		return "thinking_signature_invalid", "invalid_request_error", true
	case upstreamCode == "previous_response_not_found" || strings.Contains(lower, "previous_response_not_found") || strings.Contains(lower, "previous_response_id") && strings.Contains(lower, "not found"):
		return "previous_response_not_found", "invalid_request_error", true
	case statusCode == http.StatusUnauthorized || upstreamType == "authentication_error" || upstreamCode == "invalid_api_key" || strings.Contains(lower, "invalid or expired token") || strings.Contains(lower, "refresh_token_reused"):
		return "auth_unavailable", "authentication_error", true
	default:
		return "", "", false
	}
}

func normalizeCodexInstructions(body []byte) []byte {
	instructions := strings.TrimSpace(gjson.GetBytes(body, "instructions").String())
	var moved []string

	body, movedFromInput := moveCodexSystemMessagesToInstructions(body, "input")
	moved = append(moved, movedFromInput...)
	body, movedFromMessages := moveCodexSystemMessagesToInstructions(body, "messages")
	moved = append(moved, movedFromMessages...)

	if len(moved) > 0 {
		parts := make([]string, 0, len(moved)+1)
		if instructions != "" {
			parts = append(parts, instructions)
		}
		parts = append(parts, moved...)
		instructions = strings.Join(parts, "\n\n")
	}
	body, _ = sjson.SetBytes(body, "instructions", instructions)
	return body
}

func moveCodexSystemMessagesToInstructions(body []byte, path string) ([]byte, []string) {
	itemsResult := gjson.GetBytes(body, path)
	if !itemsResult.Exists() || !itemsResult.IsArray() {
		return body, nil
	}

	items := itemsResult.Array()
	kept := make([][]byte, 0, len(items))
	moved := make([]string, 0)
	changed := false
	for _, item := range items {
		itemType := strings.TrimSpace(item.Get("type").String())
		role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
		if (itemType == "" || itemType == "message") && (role == "system" || role == "developer") {
			changed = true
			if text := codexInstructionTextFromMessage(item); text != "" {
				moved = append(moved, text)
			}
			continue
		}
		kept = append(kept, []byte(item.Raw))
	}
	if !changed {
		return body, nil
	}

	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, raw := range kept {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(raw)
	}
	buf.WriteByte(']')
	body, _ = sjson.SetRawBytes(body, path, buf.Bytes())
	return body, moved
}

func codexInstructionTextFromMessage(item gjson.Result) string {
	content := item.Get("content")
	if !content.Exists() || content.Type == gjson.Null {
		return ""
	}
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String())
	}
	if !content.IsArray() {
		return strings.TrimSpace(content.String())
	}

	parts := make([]string, 0)
	content.ForEach(func(_, part gjson.Result) bool {
		text := strings.TrimSpace(part.Get("text").String())
		if text == "" {
			text = strings.TrimSpace(part.Get("input_text").String())
		}
		if text == "" && part.Type == gjson.String {
			text = strings.TrimSpace(part.String())
		}
		if text != "" {
			parts = append(parts, text)
		}
		return true
	})
	return strings.Join(parts, "\n")
}

var imageGenToolJSON = []byte(`{"type":"image_generation","output_format":"png"}`)
var imageGenToolArrayJSON = []byte(`[{"type":"image_generation","output_format":"png"}]`)
var webSearchToolJSON = []byte(`{"type":"web_search"}`)
var webSearchToolArrayJSON = []byte(`[{"type":"web_search"}]`)

func isCodexWebSearchToolType(toolType string) bool {
	switch strings.TrimSpace(toolType) {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11":
		return true
	default:
		return false
	}
}

// ensureWebSearchToolForHistory reconciles replayed web_search_call input items
// with the request's tool declarations so upstream Codex does not fail with
// "response protection is unavailable" (issue #6770). Standard Responses
// requests receive a {"type":"web_search"} tool declaration when missing, while
// Responses Lite requests (which omit top-level hosted tools) strip the
// replayed search items.
func ensureWebSearchToolForHistory(body []byte, headers http.Header) []byte {
	if !bytes.Contains(body, []byte("web_search_call")) {
		return body
	}
	input := util.GetGJSONBytesNoCopy(body, "input")
	if !input.IsArray() {
		return body
	}
	hasWebSearchCall := false
	input.ForEach(func(_, item gjson.Result) bool {
		if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
			hasWebSearchCall = true
			return false
		}
		return true
	})
	if !hasWebSearchCall {
		return body
	}

	tools := util.GetGJSONBytesNoCopy(body, "tools")
	if tools.IsArray() {
		for _, t := range tools.Array() {
			if isCodexWebSearchToolType(t.Get("type").String()) {
				return body
			}
		}
	}

	if isCodexResponsesLiteRequest(body, headers) {
		items := input.Array()
		rebuilt := make([]string, 0, len(items))
		for _, item := range items {
			if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
				continue
			}
			rebuilt = append(rebuilt, item.Raw)
		}
		updated, errSet := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(rebuilt, ",")+"]"))
		if errSet != nil {
			return body
		}
		return updated
	}

	if !tools.Exists() || !tools.IsArray() {
		updated, errSet := sjson.SetRawBytes(body, "tools", webSearchToolArrayJSON)
		if errSet != nil {
			return body
		}
		return updated
	}
	updated, errSet := sjson.SetRawBytes(body, "tools.-1", webSearchToolJSON)
	if errSet != nil {
		return body
	}
	return updated
}

func isCodexFreePlanAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["plan_type"]), "free")
}

// isChatGPTCodexBackendBaseURL reports whether baseURL targets the ChatGPT
// Codex backend (chatgpt.com), which applies stricter payload rules than
// third-party Responses-compatible endpoints.
func isChatGPTCodexBackendBaseURL(baseURL string) bool {
	parsed, errParse := url.Parse(strings.TrimSpace(baseURL))
	if errParse != nil || parsed == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	return host == "chatgpt.com" || strings.HasSuffix(host, ".chatgpt.com")
}

// shouldNormalizeCodexInputAudioToDataURL reports whether the target Codex
// upstream is the ChatGPT Codex backend, which expects input_audio content
// parts to use a sibling audio_url data URL instead of a nested input_audio object.
func shouldNormalizeCodexInputAudioToDataURL(baseURL string) bool {
	return isChatGPTCodexBackendBaseURL(baseURL)
}

func isCodexResponsesLiteRequest(body []byte, headers http.Header) bool {
	if strings.EqualFold(strings.TrimSpace(headers.Get(codexResponsesLiteHeader)), "true") {
		return true
	}
	value := gjson.GetBytes(body, codexResponsesLiteMetadata)
	if !value.Exists() {
		return false
	}
	return value.Type == gjson.True || value.Type == gjson.String && strings.EqualFold(strings.TrimSpace(value.String()), "true")
}

func ensureImageGenerationTool(body []byte, baseModel string, auth *cliproxyauth.Auth, headers http.Header) []byte {
	if isCodexResponsesLiteRequest(body, headers) {
		return body
	}
	modelName := strings.TrimSpace(thinking.ParseSuffix(baseModel).ModelName)
	docModelName := strings.TrimSpace(thinking.ParseSuffix(gjson.GetBytes(body, "model").String()).ModelName)
	if modelName == "" {
		modelName = docModelName
	}
	if helps.CodexModelSkipsAutoImageGeneration(modelName) || (docModelName != "" && docModelName != modelName && helps.CodexModelSkipsAutoImageGeneration(docModelName)) {
		return body
	}
	// Retained for compatibility with earlier catalog entries that still carry
	// a trailing "spark" model suffix.
	if strings.HasSuffix(modelName, "spark") || strings.HasSuffix(docModelName, "spark") {
		return body
	}
	if isCodexFreePlanAuth(auth) {
		return body
	}

	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		body, _ = sjson.SetRawBytes(body, "tools", imageGenToolArrayJSON)
		return body
	}
	for _, t := range tools.Array() {
		if t.Get("type").String() == "image_generation" {
			return body
		}
	}
	body, _ = sjson.SetRawBytes(body, "tools.-1", imageGenToolJSON)
	return body
}

func normalizeCodexParallelToolCalls(body []byte, headers http.Header) []byte {
	if isCodexResponsesLiteRequest(body, headers) {
		body, _ = sjson.SetBytes(body, "parallel_tool_calls", false)
		return body
	}
	return normalizeCodexParallelToolCallsForTools(body)
}

func normalizeCodexParallelToolCallsForTools(body []byte) []byte {
	if !gjson.GetBytes(body, "parallel_tool_calls").Exists() {
		return body
	}

	tools := gjson.GetBytes(body, "tools")
	hasTools := tools.Exists() && tools.IsArray() && len(tools.Array()) > 0
	if hasTools {
		return body
	}

	body, _ = sjson.DeleteBytes(body, "parallel_tool_calls")
	return body
}

type codexReasoningReplayScope struct {
	modelName          string
	sessionKey         string
	requestFingerprint string
}

func (s codexReasoningReplayScope) valid() bool {
	return strings.TrimSpace(s.modelName) != "" && strings.TrimSpace(s.sessionKey) != ""
}

func codexReasoningReplaySessionKeyFromPayload(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	if sessionID := strings.TrimSpace(gjson.GetBytes(payload, "client_metadata.x-codex-window-id").String()); sessionID != "" {
		return "window:" + sessionID
	}
	return ""
}

func codexReasoningReplaySessionKeyFromHeaders(headers http.Header) string {
	if headers == nil {
		return ""
	}
	for key, values := range headers {
		if !strings.EqualFold(key, "Session_id") && !strings.EqualFold(key, "Session-Id") {
			continue
		}
		for _, value := range values {
			if sessionID := strings.TrimSpace(value); sessionID != "" {
				return "session-id:" + sessionID
			}
		}
	}
	if windowID := strings.TrimSpace(headers.Get("X-Codex-Window-Id")); windowID != "" {
		return "window:" + windowID
	}
	return ""
}

func codexClaudeCodeReplaySessionKey(ctx context.Context, payload []byte, headers http.Header) string {
	sessionKey, _ := helps.ClaudeCodeExecutionScope(ctx, payload, headers)
	return sessionKey
}

func codexReasoningReplaySessionKey(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte) string {
	if from == sdktranslator.FromString("claude") {
		if sessionKey := codexClaudeCodeReplaySessionKey(ctx, req.Payload, opts.Headers); sessionKey != "" {
			return sessionKey
		}
		// Fallback for Claude clients that only embed session IDs in metadata.user_id JSON.
		userID := strings.TrimSpace(gjson.GetBytes(req.Payload, "metadata.user_id").String())
		if strings.HasPrefix(userID, "{") {
			if sessionID := strings.TrimSpace(gjson.Get(userID, "session_id").String()); sessionID != "" {
				return "claude:" + sessionID + ":agent:" + helps.ClaudeCodeMainAgentID
			}
		}
	}
	if key := codexReasoningReplaySessionKeyFromPayload(body); key != "" {
		return key
	}
	if key := codexReasoningReplaySessionKeyFromHeaders(opts.Headers); key != "" {
		return key
	}
	if key := codexReasoningReplaySessionKeyFromHeaders(reqToHeaders(ctx)); key != "" {
		return key
	}
	return ""
}

func codexReasoningReplayScopeFromRequest(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte) codexReasoningReplayScope {
	modelName := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if modelName == "" {
		modelName = thinking.ParseSuffix(req.Model).ModelName
	}
	inputItems := gjson.GetBytes(body, "input").Array()
	return codexReasoningReplayScope{
		modelName:          modelName,
		sessionKey:         codexReasoningReplaySessionKey(ctx, from, req, opts, body),
		requestFingerprint: codexReplayInputPrefixFingerprint(inputItems, len(inputItems)),
	}
}

func applyCodexReasoningReplayCache(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte) ([]byte, codexReasoningReplayScope, error) {
	scope := codexReasoningReplayScopeFromRequest(ctx, from, req, opts, body)
	if !scope.valid() || from != sdktranslator.FromString("claude") {
		return body, scope, nil
	}
	cachedItems, ok, err := getCodexReasoningReplayItemsRequired(ctx, scope.modelName, scope.sessionKey)
	if err != nil {
		return body, scope, fmt.Errorf("codex executor: load reasoning replay cache: %w", err)
	}
	if !ok || len(cachedItems) == 0 {
		return body, scope, nil
	}
	if hasReasoningInput(body) {
		return body, scope, nil
	}

	if hasCodexReasoningReplayTurnMarkers(cachedItems) {
		if updated, inserted := insertCodexReasoningReplayTurns(body, cachedItems); inserted {
			return updated, scope, nil
		}
		return body, scope, nil
	}

	matchedOutputByCallID := claudeToolResultOutputsByCallID(req.Payload)
	replayItems := filterReplayItemsForClaudeOutputs(cachedItems, matchedOutputByCallID)
	if len(replayItems) == 0 {
		return body, scope, nil
	}

	inputItems := gjson.GetBytes(body, "input").Array()
	insertAt := claudeReplayInsertIndex(inputItems)
	updated, err := insertReplayItems(body, replayItems, insertAt)
	if err != nil {
		return body, scope, nil
	}
	return updated, scope, nil
}

func hasCodexReasoningReplayTurnMarkers(items [][]byte) bool {
	for _, item := range items {
		if strings.TrimSpace(gjson.GetBytes(item, "type").String()) == internalcache.CodexReasoningReplayTurnType {
			return true
		}
	}
	return false
}

func cacheCodexReasoningReplayFromCompleted(scope codexReasoningReplayScope, completedData []byte) {
	if !scope.valid() {
		return
	}
	output := gjson.GetBytes(completedData, "response.output")
	if !output.IsArray() {
		return
	}
	replayItems := make([][]byte, 0, len(output.Array()))
	callIDs := make([]string, 0)
	assistantFingerprint := ""
	for _, item := range output.Array() {
		switch strings.TrimSpace(item.Get("type").String()) {
		case "reasoning":
			replayItems = append(replayItems, []byte(item.Raw))
		case "function_call", "custom_tool_call":
			replayItems = append(replayItems, []byte(item.Raw))
			if callID := strings.TrimSpace(item.Get("call_id").String()); callID != "" {
				callIDs = append(callIDs, callID)
			}
		case "message":
			if fingerprint := codexReplayAssistantMessageFingerprint(item); fingerprint != "" {
				assistantFingerprint = fingerprint
			}
		}
	}
	if len(replayItems) == 0 {
		return
	}

	hasher := sha256.New()
	_, _ = hasher.Write([]byte(scope.requestFingerprint))
	_, _ = hasher.Write([]byte("\x00assistant\x00" + assistantFingerprint))
	for _, callID := range callIDs {
		_, _ = hasher.Write([]byte("\x00call\x00" + callID))
	}
	for _, item := range replayItems {
		_, _ = hasher.Write([]byte("\x00item\x00"))
		_, _ = hasher.Write(item)
	}
	marker := []byte(`{"type":"` + internalcache.CodexReasoningReplayTurnType + `"}`)
	marker, _ = sjson.SetBytes(marker, "id", hex.EncodeToString(hasher.Sum(nil)))
	if assistantFingerprint != "" {
		marker, _ = sjson.SetBytes(marker, "assistant_fingerprint", assistantFingerprint)
	}
	if scope.requestFingerprint != "" {
		marker, _ = sjson.SetBytes(marker, "request_fingerprint", scope.requestFingerprint)
	}
	for _, callID := range callIDs {
		marker, _ = sjson.SetBytes(marker, "call_ids.-1", callID)
	}
	items := make([][]byte, 0, len(replayItems)+1)
	items = append(items, marker)
	items = append(items, replayItems...)
	internalcache.AppendCodexReasoningReplayItemsBestEffort(context.Background(), scope.modelName, scope.sessionKey, items)
}

func clearCodexReasoningReplayOnInvalidSignature(scope codexReasoningReplayScope, eventData []byte) {
	if !scope.valid() {
		return
	}
	if !strings.EqualFold(gjson.GetBytes(eventData, "type").String(), "response.failed") {
		return
	}
	if code, errType, ok := codexStatusErrorClassification(http.StatusBadRequest, eventData); ok && code == "thinking_signature_invalid" && errType == "invalid_request_error" {
		internalcache.DeleteCodexReasoningReplayItem(scope.modelName, scope.sessionKey)
	}
}

type codexReasoningReplayTurn struct {
	marked               bool
	assistantFingerprint string
	requestFingerprint   string
	callIDs              []string
	items                [][]byte
}

func insertCodexReasoningReplayTurns(body []byte, replayItems [][]byte) ([]byte, bool) {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() || len(replayItems) == 0 {
		return body, false
	}
	inputItems := input.Array()
	turns := splitCodexReasoningReplayTurns(replayItems)
	insertions := make(map[int][][]byte)
	usedAnchorIndexes := make(map[int]bool)
	fallbackAnchorEnd := len(inputItems) - 1
	inserted := false
	for turnIndex := len(turns) - 1; turnIndex >= 0; turnIndex-- {
		turn := turns[turnIndex]
		if len(turn.items) == 0 {
			continue
		}
		if !turn.marked {
			if hasReasoningInput(body) {
				continue
			}
			items := turn.items
			index := claudeReplayInsertIndex(inputItems)
			insertions[index] = append(items, insertions[index]...)
			inserted = true
			continue
		}

		anchorIndex, matched := codexReasoningReplayTurnAnchorIndex(inputItems, turn, fallbackAnchorEnd, usedAnchorIndexes)
		if !matched {
			// Fallback for Claude requests that only expose tool outputs without assistant anchors.
			if hasReasoningInput(body) {
				continue
			}
			items := filterCodexReasoningReplayTurnItems(inputItems, turn.items)
			if len(items) == 0 {
				continue
			}
			items = codexAlignReasoningReplayToolCallIDs(inputItems, items)
			index := claudeReplayInsertIndex(inputItems)
			insertions[index] = append(items, insertions[index]...)
			inserted = true
			continue
		}
		usedAnchorIndexes[anchorIndex] = true
		if turn.requestFingerprint == "" {
			fallbackAnchorEnd = anchorIndex - 1
		}
		items := filterCodexReasoningReplayTurnItems(inputItems, turn.items)
		if len(items) == 0 {
			continue
		}
		items = codexAlignReasoningReplayToolCallIDs(inputItems, items)
		insertions[anchorIndex] = append(items, insertions[anchorIndex]...)
		inserted = true
	}
	if !inserted {
		return body, false
	}

	parts := make([]string, 0, len(inputItems)+len(replayItems))
	for index, inputItem := range inputItems {
		for _, replayItem := range insertions[index] {
			parts = append(parts, string(replayItem))
		}
		parts = append(parts, inputItem.Raw)
	}
	for _, replayItem := range insertions[len(inputItems)] {
		parts = append(parts, string(replayItem))
	}
	updated, err := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(parts, ",")+"]"))
	if err != nil {
		return body, false
	}
	return updated, true
}

func splitCodexReasoningReplayTurns(items [][]byte) []codexReasoningReplayTurn {
	turns := make([]codexReasoningReplayTurn, 0)
	current := codexReasoningReplayTurn{}
	appendCurrent := func() {
		if len(current.items) > 0 {
			turns = append(turns, current)
		}
	}
	for _, item := range items {
		itemResult := gjson.ParseBytes(item)
		if strings.TrimSpace(itemResult.Get("type").String()) == internalcache.CodexReasoningReplayTurnType {
			appendCurrent()
			current = codexReasoningReplayTurn{
				marked:               true,
				assistantFingerprint: strings.TrimSpace(itemResult.Get("assistant_fingerprint").String()),
				requestFingerprint:   strings.TrimSpace(itemResult.Get("request_fingerprint").String()),
			}
			if callIDs := itemResult.Get("call_ids"); callIDs.IsArray() {
				for _, callIDResult := range callIDs.Array() {
					if callID := strings.TrimSpace(callIDResult.String()); callID != "" {
						current.callIDs = append(current.callIDs, callID)
					}
				}
			}
			continue
		}
		current.items = append(current.items, item)
	}
	appendCurrent()
	return turns
}

func codexReasoningReplayTurnAnchorIndex(inputItems []gjson.Result, turn codexReasoningReplayTurn, fallbackEnd int, used map[int]bool) (int, bool) {
	searchEnd := fallbackEnd
	if turn.requestFingerprint != "" {
		searchEnd = len(inputItems) - 1
	}
	if searchEnd >= len(inputItems) {
		searchEnd = len(inputItems) - 1
	}
	matchesRequestPrefix := func(index int) bool {
		return turn.requestFingerprint == "" || codexReplayInputPrefixFingerprint(inputItems, index) == turn.requestFingerprint
	}
	if len(turn.callIDs) > 0 {
		callIDs := make(map[string]bool)
		for _, callID := range turn.callIDs {
			for _, candidate := range codexReplayComparableCallIDs(callID) {
				callIDs[candidate] = true
			}
		}
		for index := searchEnd; index >= 0; index-- {
			if used[index] || !matchesRequestPrefix(index) {
				continue
			}
			itemType := strings.TrimSpace(inputItems[index].Get("type").String())
			if itemType != "function_call" && itemType != "custom_tool_call" && itemType != "function_call_output" && itemType != "custom_tool_call_output" {
				continue
			}
			for _, candidate := range codexReplayComparableCallIDs(inputItems[index].Get("call_id").String()) {
				if callIDs[candidate] {
					return index, true
				}
			}
		}
	}
	if turn.assistantFingerprint != "" {
		for index := searchEnd; index >= 0; index-- {
			if used[index] || !matchesRequestPrefix(index) {
				continue
			}
			if codexReplayAssistantMessageFingerprint(inputItems[index]) == turn.assistantFingerprint {
				return index, true
			}
		}
	}
	return 0, false
}

func filterCodexReasoningReplayTurnItems(inputItems []gjson.Result, items [][]byte) [][]byte {
	existingReasoning := make(map[string]bool)
	existingCalls := make(map[string]bool)
	existingOutputs := make(map[string]bool)
	for _, inputItem := range inputItems {
		itemType := strings.TrimSpace(inputItem.Get("type").String())
		switch itemType {
		case "reasoning":
			if encryptedContent := strings.TrimSpace(inputItem.Get("encrypted_content").String()); encryptedContent != "" {
				existingReasoning[encryptedContent] = true
			}
		case "function_call_output", "custom_tool_call_output":
			for _, candidate := range codexReplayComparableCallIDs(inputItem.Get("call_id").String()) {
				existingOutputs[candidate] = true
			}
		}
		for _, key := range codexReplayToolCallKeys(inputItem) {
			existingCalls[key] = true
		}
	}

	filtered := make([][]byte, 0, len(items))
	for _, item := range items {
		itemResult := gjson.ParseBytes(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "reasoning":
			if existingReasoning[strings.TrimSpace(itemResult.Get("encrypted_content").String())] {
				continue
			}
		case "function_call", "custom_tool_call":
			keys := codexReplayToolCallKeys(itemResult)
			if len(keys) == 0 || codexReplayAnyToolCallKeyExists(existingCalls, keys) {
				continue
			}
			hasMatchingOutput := false
			for _, candidate := range codexReplayComparableCallIDs(itemResult.Get("call_id").String()) {
				if existingOutputs[candidate] {
					hasMatchingOutput = true
					break
				}
			}
			if !hasMatchingOutput {
				continue
			}
			for _, key := range keys {
				existingCalls[key] = true
			}
		default:
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func codexReplayAssistantMessageFingerprint(item gjson.Result) string {
	itemType := strings.TrimSpace(item.Get("type").String())
	if itemType != "" && itemType != "message" {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(item.Get("role").String()), "assistant") {
		return ""
	}
	content := item.Get("content")
	var builder strings.Builder
	if content.Type == gjson.String {
		builder.WriteString(content.String())
	} else if content.IsArray() {
		for _, part := range content.Array() {
			switch strings.TrimSpace(part.Get("type").String()) {
			case "input_text", "output_text":
				builder.WriteString(part.Get("text").String())
			case "refusal":
				builder.WriteString("\x00refusal\x00")
				builder.WriteString(part.Get("refusal").String())
			default:
				return ""
			}
		}
	} else {
		return ""
	}
	if builder.Len() == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return hex.EncodeToString(sum[:])
}

func codexReplayInputPrefixFingerprint(inputItems []gjson.Result, end int) string {
	if end < 0 || end > len(inputItems) {
		return ""
	}
	hasher := sha256.New()
	for index := 0; index < end; index++ {
		_, _ = hasher.Write([]byte("\x00item\x00"))
		_, _ = hasher.Write([]byte(inputItems[index].Raw))
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

func codexAlignReasoningReplayToolCallIDs(inputItems []gjson.Result, replayItems [][]byte) [][]byte {
	outputCallIDs := codexReplayOutputCallIDs(inputItems)
	if len(outputCallIDs) == 0 {
		return replayItems
	}
	aligned := make([][]byte, 0, len(replayItems))
	for _, item := range replayItems {
		itemResult := gjson.ParseBytes(item)
		itemType := strings.TrimSpace(itemResult.Get("type").String())
		if itemType != "function_call" && itemType != "custom_tool_call" {
			aligned = append(aligned, item)
			continue
		}
		callID := strings.TrimSpace(itemResult.Get("call_id").String())
		for _, candidate := range codexReplayComparableCallIDs(callID) {
			replacement, ok := outputCallIDs[candidate]
			if !ok || replacement == "" || replacement == callID {
				continue
			}
			updated, errSet := sjson.SetBytes(item, "call_id", replacement)
			if errSet == nil {
				item = updated
			}
			break
		}
		aligned = append(aligned, item)
	}
	return aligned
}

func codexReplayOutputCallIDs(inputItems []gjson.Result) map[string]string {
	out := make(map[string]string)
	for _, inputItem := range inputItems {
		itemType := strings.TrimSpace(inputItem.Get("type").String())
		if itemType != "function_call_output" && itemType != "custom_tool_call_output" {
			continue
		}
		callID := strings.TrimSpace(inputItem.Get("call_id").String())
		if callID == "" {
			continue
		}
		for _, candidate := range codexReplayComparableCallIDs(callID) {
			out[candidate] = callID
		}
	}
	return out
}

func codexReplayToolCallKeys(item gjson.Result) []string {
	itemType := strings.TrimSpace(item.Get("type").String())
	if itemType != "function_call" && itemType != "custom_tool_call" {
		return nil
	}
	keys := make([]string, 0, 4)
	for _, candidate := range codexReplayComparableCallIDs(item.Get("call_id").String()) {
		keys = append(keys, "call:"+candidate)
	}
	if name := strings.TrimSpace(item.Get("name").String()); name != "" {
		keys = append(keys, "name:"+name)
	}
	return keys
}

func codexReplayAnyToolCallKeyExists(existing map[string]bool, keys []string) bool {
	for _, key := range keys {
		if existing[key] {
			return true
		}
	}
	return false
}

func codexReplayComparableCallIDs(callID string) []string {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil
	}
	candidates := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	appendCandidate := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || seen[candidate] {
			return
		}
		seen[candidate] = true
		candidates = append(candidates, candidate)
	}
	appendCandidate(callID)
	appendCandidate(shortenCodexReplayCallIDIfNeeded(callID))
	sanitized := util.SanitizeClaudeToolID(callID)
	appendCandidate(sanitized)
	appendCandidate(shortenCodexReplayCallIDIfNeeded(sanitized))
	return candidates
}

func newCodexFailedEventErr(eventData []byte) error {
	message := strings.TrimSpace(gjson.GetBytes(eventData, "response.error.message").String())
	if message == "" {
		message = strings.TrimSpace(gjson.GetBytes(eventData, "error.message").String())
	}
	if message == "" {
		message = strings.TrimSpace(gjson.GetBytes(eventData, "message").String())
	}
	if message == "" {
		message = strings.TrimSpace(string(eventData))
	}
	body := []byte(`{"error":{}}`)
	if errType := strings.TrimSpace(gjson.GetBytes(eventData, "response.error.type").String()); errType != "" {
		body, _ = sjson.SetBytes(body, "error.type", errType)
	}
	if code := strings.TrimSpace(gjson.GetBytes(eventData, "response.error.code").String()); code != "" {
		body, _ = sjson.SetBytes(body, "error.code", code)
	}
	body, _ = sjson.SetBytes(body, "error.message", message)
	return newCodexStatusErr(http.StatusBadRequest, body)
}

func publishCodexImageToolUsage(ctx context.Context, reporter *helps.UsageReporter, body []byte, eventData []byte) {
	if reporter == nil {
		return
	}
	detail, ok := helps.ParseCodexImageToolUsage(eventData)
	if !ok {
		return
	}
	reporter.PublishAdditionalModel(ctx, codexImageGenerationToolModel(body), detail)
}

func reqToHeaders(ctx context.Context) http.Header {
	if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		return ginCtx.Request.Header
	}
	return nil
}

func hasReasoningInput(body []byte) bool {
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").String() == "reasoning" {
			return true
		}
	}
	return false
}

func claudeReplayInsertIndex(items []gjson.Result) int {
	for index, item := range items {
		itemType := item.Get("type").String()
		if itemType == "message" && item.Get("role").String() == "assistant" {
			return index
		}
		if itemType == "function_call_output" {
			return index
		}
	}
	return 0
}

func insertReplayItems(body []byte, replayItems [][]byte, insertAt int) ([]byte, error) {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		input = gjson.ParseBytes([]byte(`[]`))
	}
	arr := input.Array()
	parts := make([][]byte, 0, len(arr)+len(replayItems))
	for index, item := range arr {
		if index == insertAt {
			parts = append(parts, replayItems...)
		}
		parts = append(parts, []byte(item.Raw))
	}
	if insertAt >= len(arr) {
		parts = append(parts, replayItems...)
	}
	joined := []byte("[]")
	if len(parts) > 0 {
		var buf bytes.Buffer
		buf.WriteByte('[')
		for index, part := range parts {
			if index > 0 {
				buf.WriteByte(',')
			}
			buf.Write(part)
		}
		buf.WriteByte(']')
		joined = buf.Bytes()
	}
	return sjson.SetRawBytes(body, "input", joined)
}

func claudeToolResultOutputsByCallID(payload []byte) map[string][]byte {
	matched := make(map[string][]byte)
	messages := gjson.GetBytes(payload, "messages")
	if !messages.IsArray() {
		return matched
	}
	for _, message := range messages.Array() {
		contents := message.Get("content")
		if !contents.IsArray() {
			continue
		}
		for _, content := range contents.Array() {
			if content.Get("type").String() != "tool_result" {
				continue
			}
			toolUseID := strings.TrimSpace(content.Get("tool_use_id").String())
			callID := shortenCodexReplayCallIDIfNeeded(toolUseID)
			if callID == "" {
				continue
			}
			output := []byte(`{"type":"function_call_output"}`)
			output, _ = sjson.SetBytes(output, "call_id", callID)
			if contentValue := content.Get("content"); contentValue.IsArray() {
				toolResultContent := []byte(`[]`)
				toolResultIndex := 0
				for _, entry := range contentValue.Array() {
					if entry.Get("type").String() != "text" {
						continue
					}
					text := entry.Get("text").String()
					if isResponsesContent(text) {
						for _, block := range gjson.Parse(text).Array() {
							toolResultContent, _ = sjson.SetRawBytes(toolResultContent, fmt.Sprintf("%d", toolResultIndex), []byte(block.Raw))
							toolResultIndex++
						}
						continue
					}
					toolResultContent, _ = sjson.SetBytes(toolResultContent, fmt.Sprintf("%d.type", toolResultIndex), "input_text")
					toolResultContent, _ = sjson.SetBytes(toolResultContent, fmt.Sprintf("%d.text", toolResultIndex), text)
					toolResultIndex++
				}
				if toolResultIndex > 0 {
					output, _ = sjson.SetRawBytes(output, "output", toolResultContent)
				}
			} else {
				text := content.Get("content").String()
				if isResponsesContent(text) {
					output, _ = sjson.SetRawBytes(output, "output", []byte(text))
				} else {
					output, _ = sjson.SetBytes(output, "output", text)
				}
			}
			for _, candidate := range codexReplayComparableCallIDs(toolUseID) {
				matched[candidate] = output
			}
		}
	}
	return matched
}

func isResponsesContent(text string) bool {
	if !gjson.Valid(text) {
		return false
	}
	content := gjson.Parse(text)
	if !content.IsArray() {
		return false
	}
	blocks := content.Array()
	if len(blocks) == 0 {
		return false
	}
	if !blocks[0].Get("type").Exists() {
		return false
	}
	for _, block := range blocks {
		switch block.Get("type").String() {
		case "input_text", "input_image", "text", "image", "output_text":
			continue
		default:
			return false
		}
	}
	return true
}

func filterReplayItemsForClaudeOutputs(cachedItems [][]byte, outputs map[string][]byte) [][]byte {
	replayItems := make([][]byte, 0, len(cachedItems))
	for _, item := range cachedItems {
		itemType := gjson.GetBytes(item, "type").String()
		if itemType == internalcache.CodexReasoningReplayTurnType {
			continue
		}
		switch itemType {
		case "reasoning":
			replayItems = append(replayItems, item)
		case "function_call":
			var output []byte
			for _, candidate := range codexReplayComparableCallIDs(gjson.GetBytes(item, "call_id").String()) {
				if matched, ok := outputs[candidate]; ok {
					output = matched
					break
				}
			}
			if len(output) == 0 {
				continue
			}
			callID := strings.TrimSpace(gjson.GetBytes(output, "call_id").String())
			updated := item
			updated, _ = sjson.SetBytes(updated, "call_id", callID)
			replayItems = append(replayItems, updated)
		case "custom_tool_call":
			continue
		}
	}
	return replayItems
}

func shortenCodexReplayCallIDIfNeeded(id string) string {
	const limit = 64
	id = strings.TrimSpace(id)
	if len(id) <= limit {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "_" + hex.EncodeToString(sum[:8])
	prefixLen := limit - len(suffix)
	if prefixLen <= 0 {
		return suffix[len(suffix)-limit:]
	}
	return id[:prefixLen] + suffix
}

func codexImageGenerationToolModel(body []byte) string {
	tools := gjson.GetBytes(body, "tools")
	if tools.IsArray() {
		for _, tool := range tools.Array() {
			if tool.Get("type").String() != "image_generation" {
				continue
			}
			if model := strings.TrimSpace(tool.Get("model").String()); model != "" {
				return model
			}
			break
		}
	}
	return codexDefaultImageToolModel
}

func isCodexModelCapacityError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	candidates := []string{
		gjson.GetBytes(errorBody, "error.message").String(),
		gjson.GetBytes(errorBody, "message").String(),
		string(errorBody),
	}
	for _, candidate := range candidates {
		lower := strings.ToLower(strings.TrimSpace(candidate))
		if lower == "" {
			continue
		}
		if strings.Contains(lower, "model is at capacity") ||
			strings.Contains(lower, "model_at_capacity") ||
			strings.Contains(lower, "model_is_at_capacity") {
			return true
		}
	}
	return false
}

// isCodexTurnRateLimitError reports a Codex per-turn admission rejection
// (error.code == "turn_rate_limit_exceeded"). The capacity-message fallback
// applies only when no dedicated error code is present; an explicit other
// code keeps its existing handling.
func isCodexTurnRateLimitError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	codes := []string{
		gjson.GetBytes(errorBody, "error.code").String(),
		gjson.GetBytes(errorBody, "code").String(),
		gjson.GetBytes(errorBody, "body.error.code").String(),
	}
	hasOtherCode := false
	for _, candidate := range codes {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if strings.EqualFold(candidate, "turn_rate_limit_exceeded") {
			return true
		}
		hasOtherCode = true
	}
	if hasOtherCode {
		return false
	}
	errorTypes := []string{
		gjson.GetBytes(errorBody, "error.type").String(),
		gjson.GetBytes(errorBody, "type").String(),
		gjson.GetBytes(errorBody, "body.error.type").String(),
	}
	rateLimitTyped := false
	for _, candidate := range errorTypes {
		if strings.EqualFold(strings.TrimSpace(candidate), "rate_limit_error") {
			rateLimitTyped = true
			break
		}
	}
	if !rateLimitTyped {
		return false
	}
	messages := []string{
		gjson.GetBytes(errorBody, "error.message").String(),
		gjson.GetBytes(errorBody, "message").String(),
		gjson.GetBytes(errorBody, "body.error.message").String(),
	}
	for _, candidate := range messages {
		if strings.Contains(strings.ToLower(strings.TrimSpace(candidate)), "at capacity") {
			return true
		}
	}
	return false
}

// codexErrorCodeOf returns the dedicated error code across the layouts the
// Codex upstream uses.
func codexErrorCodeOf(errorBody []byte) string {
	for _, path := range []string{"error.code", "code", "body.error.code"} {
		if code := strings.TrimSpace(gjson.GetBytes(errorBody, path).String()); code != "" {
			return code
		}
	}
	return ""
}

// isCodexTransientCapacityError covers every Codex capacity rejection that
// is transient and model-scoped: the legacy model-at-capacity wording and
// the per-turn admission rejection. An explicit error code other than the
// capacity codes keeps its existing handling, so a generic
// rate_limit_exceeded rejection is never downgraded by message text.
func isCodexTransientCapacityError(errorBody []byte) bool {
	if strings.EqualFold(codexErrorCodeOf(errorBody), "server_is_overloaded") {
		return true
	}
	if code := codexErrorCodeOf(errorBody); code != "" &&
		!strings.EqualFold(code, "turn_rate_limit_exceeded") &&
		!strings.EqualFold(code, "model_at_capacity") &&
		!strings.EqualFold(code, "model_is_at_capacity") {
		return false
	}
	return isCodexModelCapacityError(errorBody) || isCodexTurnRateLimitError(errorBody)
}

const codexBootstrapMaxBufferedEvents = 16

func isCodexHandshakeMetadataEvent(eventType string) bool {
	switch eventType {
	// response.metadata carries prompt-moderation flags, not generated output. Upstream now sends it
	// during stream bootstrap, so it must buffer like the other handshake metadata events.
	case "response.created", "response.in_progress", "codex.rate_limits", "codex.response.metadata", "response.metadata":
		return true
	default:
		return false
	}
}

func isCodexOverloadBootstrapFailure(body []byte) bool {
	if isCodexTransientCapacityError(body) {
		return true
	}
	errorType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.type").String()))
	errorCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.code").String()))
	errorMessage := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.message").String()))
	if errorMessage == "" {
		errorMessage = strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "message").String()))
	}
	switch {
	case errorType == "service_unavailable_error", errorCode == "server_is_overloaded":
		return true
	case errorType == "rate_limit_error", errorCode == "rate_limit_exceeded":
		return true
	case (errorType == "server_error" || errorCode == "server_error") && strings.Contains(errorMessage, "you can retry your request"):
		return true
	default:
		return false
	}
}

// codexUsageLimitMaxCooldown caps an upstream-reported quota reset. Codex
// echoes resets_at/resets_in_seconds for whichever quota window the backend
// chooses, and the multi-day secondary window can be reported while the
// exhausted window is the short primary one. Trusting it unbounded parks a
// healthy credential for days after the limit has already cleared.
const codexUsageLimitMaxCooldown = 6 * time.Hour

// codexQuotaErrorScope classifies a Codex error body once so HTTP, SSE, and
// WebSocket error builders share the exact same credential-scope and capacity
// decisions.
func codexQuotaErrorScope(body []byte, modelLevelCooling bool) (isUsageLimit bool, isAccountQuota bool, credentialScoped bool, transientCapacity bool) {
	isUsageLimit = isCodexUsageLimitError(body)
	isAccountQuota = isCodexAccountQuotaError(body)
	credentialScoped = isAccountQuota || (isUsageLimit && !modelLevelCooling)
	transientCapacity = !isUsageLimit && !isAccountQuota && isCodexTransientCapacityError(body)
	return isUsageLimit, isAccountQuota, credentialScoped, transientCapacity
}

func parseCodexRetryAfter(statusCode int, errorBody []byte, now time.Time) *time.Duration {
	if statusCode != http.StatusTooManyRequests || len(errorBody) == 0 {
		return nil
	}
	// Codex emits quota resets either nested under "error" or at the top level;
	// match both layouts case-insensitively.
	for _, quota := range []gjson.Result{
		gjson.GetBytes(errorBody, "error"),
		gjson.ParseBytes(errorBody),
		gjson.GetBytes(errorBody, "body.error"),
		gjson.GetBytes(errorBody, "response.error"),
	} {
		if !isCodexRetryAfterQuotaObject(quota) {
			continue
		}
		if resetsAt := quota.Get("resets_at").Int(); resetsAt > 0 {
			resetAtTime := time.Unix(resetsAt, 0)
			if resetAtTime.After(now) {
				retryAfter := min(resetAtTime.Sub(now), codexUsageLimitMaxCooldown)
				return &retryAfter
			}
		}
		if resetsInSeconds := quota.Get("resets_in_seconds").Int(); resetsInSeconds > 0 {
			retryAfter := codexUsageLimitMaxCooldown
			if resetsInSeconds < int64(codexUsageLimitMaxCooldown/time.Second) {
				retryAfter = time.Duration(resetsInSeconds) * time.Second
			}
			return &retryAfter
		}
	}
	return nil
}

// isCodexUsageLimitError reports whether the error body represents a Codex
// quota/plan-limit exhaustion (error.type == "usage_limit_reached"). This is the
// signal Codex emits when a credential's usage quota is depleted, and it carries
// reset timing (resets_at/resets_in_seconds) parsed by parseCodexRetryAfter.
// Transient per-minute rate limits (rate_limit_error/rate_limit_exceeded) are
// intentionally excluded, as they should be retried rather than cooled down.
func isCodexUsageLimitError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	candidates := []string{
		gjson.GetBytes(errorBody, "error.type").String(),
		gjson.GetBytes(errorBody, "type").String(),
	}
	for _, candidate := range candidates {
		if strings.EqualFold(strings.TrimSpace(candidate), "usage_limit_reached") {
			return true
		}
	}
	return false
}

// isCodexBillingQuotaError reports whether the error body represents
// structured billing/credit quota exhaustion that applies to the whole
// credential.
func isCodexBillingQuotaError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	for _, path := range []string{"error.code", "code", "body.error.code", "response.error.code"} {
		switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(errorBody, path).String())) {
		case "insufficient_quota", "credit_balance_exhausted":
			return true
		}
	}
	for _, path := range []string{"error.type", "type", "body.error.type", "response.error.type"} {
		if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(errorBody, path).String()), "insufficient_quota") {
			return true
		}
	}
	return false
}

// isCodexSubscriptionSharingUsageLimitError reports whether the error body
// represents a ChatGPT account-wide Subscription Sharing usage limit exhaustion
// (code == "subscription_sharing_usage_limit_exceeded"). Because the limit
// applies to the ChatGPT account rather than a single model, it always produces
// a credential-scoped HTTP 429 cooldown even when model-level cooling is enabled.
func isCodexSubscriptionSharingUsageLimitError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	for _, path := range []string{"error.code", "code", "body.error.code", "response.error.code"} {
		if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(errorBody, path).String()), "subscription_sharing_usage_limit_exceeded") {
			return true
		}
	}
	return false
}

// isCodexAccountQuotaError reports whether the error body represents an
// account-wide quota exhaustion (billing quota or ChatGPT Subscription Sharing
// usage limit) that always applies to the entire credential regardless of
// model-level cooling.
func isCodexAccountQuotaError(errorBody []byte) bool {
	return isCodexBillingQuotaError(errorBody) || isCodexSubscriptionSharingUsageLimitError(errorBody)
}

func isCodexRetryAfterQuotaObject(quota gjson.Result) bool {
	if strings.EqualFold(strings.TrimSpace(quota.Get("type").String()), "usage_limit_reached") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(quota.Get("code").String()), "subscription_sharing_usage_limit_exceeded")
}

func codexCreds(a *cliproxyauth.Auth) (apiKey, baseURL string) {
	return helps.ResolveAPIKeyAndBaseURL(a)
}

func (e *CodexExecutor) resolveCodexConfig(auth *cliproxyauth.Auth) *config.CodexKey {
	return resolveCodexKeyConfig(e.cfg, auth)
}

func resolveCodexKeyConfig(cfg *config.Config, auth *cliproxyauth.Auth) *config.CodexKey {
	if auth == nil || cfg == nil {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
		// A synthesized auth carries the index of its config entry so
		// duplicate credentials with different model mappings resolve to the
		// exact entry that produced this auth.
		if index, errIndex := strconv.Atoi(strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeConfigIndex])); errIndex == nil && index >= 0 && index < len(cfg.CodexKey) {
			entry := &cfg.CodexKey[index]
			cfgKey := strings.TrimSpace(entry.APIKey)
			cfgBase := strings.TrimSpace(entry.BaseURL)
			if (attrKey == "" || strings.EqualFold(cfgKey, attrKey)) && (attrBase == "" || strings.EqualFold(cfgBase, attrBase)) {
				return entry
			}
		}
	}
	for i := range cfg.CodexKey {
		entry := &cfg.CodexKey[i]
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
		for i := range cfg.CodexKey {
			entry := &cfg.CodexKey[i]
			if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
				return entry
			}
		}
	}
	return nil
}

// codexImageGenerationDisabledForAuth reports whether this credential opts out
// of the proxy-injected image_generation tool. The auth attribute (published by
// the config synthesizer) wins over the credential config entry; both default to
// injecting. The global multimedia.disable-image-generation modes are handled by
// the callers.
func codexImageGenerationDisabledForAuth(cfg *config.Config, auth *cliproxyauth.Auth) bool {
	if auth != nil && len(auth.Attributes) > 0 {
		if val, ok := auth.Attributes[cliproxyauth.AttributeCodexDisableImageGeneration]; ok {
			if parsed, errParse := strconv.ParseBool(strings.TrimSpace(val)); errParse == nil {
				return parsed
			}
		}
	}
	if entry := resolveCodexKeyConfig(cfg, auth); entry != nil && entry.DisableImageGeneration != nil {
		return *entry.DisableImageGeneration
	}
	return false
}

// shouldInjectCodexImageGeneration reports whether the image-generation tool
// should be injected into the request body. It returns true when no config is
// present (default-on), or when image generation is globally enabled and not
// disabled for the specific credential.
func shouldInjectCodexImageGeneration(cfg *config.Config, auth *cliproxyauth.Auth) bool {
	return cfg == nil || (cfg.DisableImageGeneration == config.DisableImageGenerationOff && !codexImageGenerationDisabledForAuth(cfg, auth))
}

// resolveCodexModelIsCompat reports whether the resolved codex-api-key config
// entry marks the requested model as is-compat. Third-party Responses-compatible
// endpoints (such as DeepSeek behind a custom base-url) replay cleartext
// thinking, so only models explicitly flagged is-compat in config skip the
// Responses reasoning sanitization.
func (e *CodexExecutor) resolveCodexModelIsCompat(auth *cliproxyauth.Auth, req cliproxyexecutor.Request, baseModel string) bool {
	entry := e.resolveCodexConfig(auth)
	if entry == nil || len(entry.Models) == 0 {
		return false
	}
	requested := strings.TrimSpace(req.Model)
	target := strings.TrimSpace(baseModel)
	for i := range entry.Models {
		name := strings.TrimSpace(entry.Models[i].Name)
		alias := strings.TrimSpace(entry.Models[i].Alias)
		if (target != "" && (strings.EqualFold(name, target) || strings.EqualFold(alias, target))) ||
			(requested != "" && (strings.EqualFold(name, requested) || strings.EqualFold(alias, requested))) {
			return entry.Models[i].IsCompat
		}
	}
	return false
}
