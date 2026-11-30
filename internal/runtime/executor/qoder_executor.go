// Package executor provides runtime execution capabilities for various AI service providers.
// This file implements the Qoder executor that proxies requests to the Qoder upstream
// using COSY authentication and custom body encoding.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	mrand "math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qoder"
	internalcache "github.com/router-for-me/CLIProxyAPI/v7/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	qoderMaxRetries     = 3
	qoderBaseRetryDelay = 1 * time.Second
	qoderMaxRetryDelay  = 30 * time.Second
	qoderAppCode        = "cosy"
	qoderSecret         = "d2FyLCB3YXIgbmV2ZXIgY2hhbmdlcw=="
)

var qoderRetryableHTTPStatus = map[int]bool{
	http.StatusBadGateway:         true,
	http.StatusServiceUnavailable: true,
	http.StatusGatewayTimeout:     true,
}

var sharedQoderSessionCache = newQoderSessionCache()

type qoderRetryConfig struct {
	MaxRetries      int
	BaseDelay       time.Duration
	MaxDelay        time.Duration
	RetryableErrors []string
}

func qoderDefaultRetryConfig() qoderRetryConfig {
	return qoderRetryConfig{
		MaxRetries: qoderMaxRetries,
		BaseDelay:  qoderBaseRetryDelay,
		MaxDelay:   qoderMaxRetryDelay,
		RetryableErrors: []string{
			"connection reset",
			"broken pipe",
			"temporary failure",
			"no such host",
			"network is unreachable",
			"i/o timeout",
			"unexpected eof",
			"eof",
		},
	}
}

func qoderIsRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			log.Debugf("qoder executor: isRetryableError: network timeout detected")
			return true
		}
	}
	var syscallErr syscall.Errno
	if errors.As(err, &syscallErr) {
		switch syscallErr {
		case syscall.ECONNRESET, syscall.ECONNREFUSED, syscall.EPIPE, syscall.ETIMEDOUT, syscall.ENETUNREACH, syscall.EHOSTUNREACH:
			log.Debugf("qoder executor: isRetryableError: syscall error %v detected", syscallErr)
			return true
		}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		log.Debugf("qoder executor: isRetryableError: net.OpError detected, op=%s", opErr.Op)
		if opErr.Err != nil {
			return qoderIsRetryableError(opErr.Err)
		}
		return true
	}
	errMsg := strings.ToLower(err.Error())
	cfg := qoderDefaultRetryConfig()
	for _, pattern := range cfg.RetryableErrors {
		if strings.Contains(errMsg, pattern) {
			log.Debugf("qoder executor: isRetryableError: pattern '%s' matched in error: %s", pattern, errMsg)
			return true
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		log.Debugf("qoder executor: isRetryableError: EOF/UnexpectedEOF detected")
		return true
	}
	return false
}

func qoderIsRetryableHTTPStatus(statusCode int) bool {
	return qoderRetryableHTTPStatus[statusCode]
}

func qoderCalculateRetryDelay(attempt int, cfg qoderRetryConfig) time.Duration {
	delay := float64(cfg.BaseDelay) * math.Pow(2, float64(attempt))
	if delay > float64(cfg.MaxDelay) {
		delay = float64(cfg.MaxDelay)
	}
	jitter := delay * 0.3 * (2*mrand.Float64() - 1)
	delay += jitter
	if delay < 0 {
		delay = float64(cfg.BaseDelay)
	}
	return time.Duration(delay)
}

func qoderLogRetryAttempt(attempt, maxRetries int, reason string, delay time.Duration) {
	log.Debugf("qoder executor: retry attempt %d/%d, reason: %s, next retry in %v", attempt+1, maxRetries, reason, delay)
}

var stdToCustom [256]byte

func init() {
	for i := range stdToCustom {
		stdToCustom[i] = 0xFF
	}
	for i := 0; i < 64; i++ {
		stdToCustom[qoder.StdAlphabet[i]] = qoder.CustomAlphabet[i]
	}
	stdToCustom['='] = byte(qoder.CustomPad)
}

// customBase64Encode encodes data using Qoder's custom base64 scheme.
// Process: standard base64 encode → segment rearrangement (split at n/3) → alphabet substitution.
func customBase64Encode(data []byte) string {
	std := base64.StdEncoding.EncodeToString(data)
	n := len(std)
	a := n / 3
	// Rearrange: last_third + middle_third + first_third
	rearranged := std[n-a:] + std[a:n-a] + std[:a]
	result := make([]byte, n)
	for i, c := range []byte(rearranged) {
		mapped := stdToCustom[c]
		if mapped == 0xFF {
			log.Errorf("qoder executor: char out of standard base64 alphabet: %c", c)
			return ""
		}
		result[i] = mapped
	}
	return string(result)
}

// QoderExecutor handles request execution against the Qoder upstream API.
type QoderExecutor struct {
	cfg                *config.Config
	updateAuthMetadata func(context.Context, string, map[string]any, []string) error
}

// NewQoderExecutor creates a new Qoder executor.
func NewQoderExecutor(cfg *config.Config) *QoderExecutor {
	return &QoderExecutor{cfg: cfg}
}

func (e *QoderExecutor) SetAuthMetadataUpdater(updater func(context.Context, string, map[string]any, []string) error) {
	e.updateAuthMetadata = updater
}

// Identifier returns the executor identifier.
func (e *QoderExecutor) Identifier() string { return "qoder" }

// qoderIdentityGuardEnabled reports whether the outbound identity-sentence
// guard (qoder.identity-guard, default on) should rewrite messages.
func (e *QoderExecutor) qoderIdentityGuardEnabled() bool {
	if e == nil || e.cfg == nil {
		return true
	}
	return e.cfg.Qoder.IdentityGuardEnabled()
}

// PrepareRequest injects Qoder COSY credentials into the outgoing HTTP request.
func (e *QoderExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	// COSY auth is built per-request in Execute/ExecuteStream, so this is minimal.
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects Qoder credentials into the request and executes it.
func (e *QoderExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("qoder executor: request is nil")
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

func (e *QoderExecutor) buildOpenAIBody(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) ([]byte, string, error) {
	return e.buildTranslatedOpenAIBody(req, opts, false)
}

func (e *QoderExecutor) buildOpenAIStreamBody(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) ([]byte, string, error) {
	return e.buildTranslatedOpenAIBody(req, opts, true)
}

func (e *QoderExecutor) buildTranslatedOpenAIBody(req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) ([]byte, string, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")

	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := bytes.Clone(originalPayloadSource)
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayload, stream)
	body := sdktranslator.TranslateRequest(from, to, baseModel, bytes.Clone(req.Payload), stream)

	body, err := thinking.ApplyThinking(body, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return nil, "", err
	}

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	body = helps.ApplyPayloadConfigWithRoot(e.cfg, baseModel, to.String(), "", body, originalTranslated, requestedModel, "")
	return body, baseModel, nil
}

// Execute performs a non-streaming chat completion request to Qoder.
func (e *QoderExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	body, _, err := e.buildOpenAIBody(req, opts)
	if err != nil {
		return resp, err
	}
	body = qoderRestoreReasoningContent(ctx, body)

	contract := fetchQoderModelContract(ctx, auth, e.cfg, baseModel)

	// Build the Qoder-specific request body wrapping the OpenAI messages
	qoderBody := e.buildQoderRequestBody(body, baseModel, contract)

	url := qoder.ChatBase + qoder.ChatPath + "?" + qoder.ChatQueryExtra
	qoderBodyJSON, errMarshal := json.Marshal(qoderBody)
	if errMarshal != nil {
		return resp, fmt.Errorf("qoder executor: failed to marshal request body: %w", errMarshal)
	}
	logQoderRequestDiagnostics(baseModel, qoderBody, qoderBodyJSON)

	// Build COSY authenticated request using the upstream SSE transport.
	httpReq, errReq := e.buildCosyRequest(ctx, auth, url, qoderBodyJSON, true, baseModel, contract)
	if errReq != nil {
		return resp, errReq
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, auth.Attributes)

	helps.RecordUpstreamRequest(ctx, e.cfg, auth, e.Identifier(), http.MethodPost, url, httpReq.Header.Clone(), qoderBodyJSON)

	retryCfg := qoderDefaultRetryConfig()
	var lastErr error
	var data []byte
	var respHeaders http.Header

	for attempt := 0; attempt < retryCfg.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := qoderCalculateRetryDelay(attempt-1, retryCfg)
			qoderLogRetryAttempt(attempt-1, retryCfg.MaxRetries, lastErr.Error(), delay)
			time.Sleep(delay)
			httpReq, errReq = e.buildCosyRequest(ctx, auth, url, qoderBodyJSON, false, baseModel, contract)
			if errReq != nil {
				return resp, errReq
			}
			util.ApplyCustomHeadersFromAttrs(httpReq, auth.Attributes)
		}

		reqBodyBytes, errBody := readHTTPRequestBody(httpReq)
		if errBody != nil {
			return resp, errBody
		}
		_, data, respHeaders, lastErr = helps.DoJSON(ctx, e.cfg, helps.UpstreamRequest{
			Provider:       e.Identifier(),
			Auth:           auth,
			Method:         http.MethodPost,
			URL:            url,
			Headers:        httpReq.Header,
			Body:           reqBodyBytes,
			SkipRequestLog: true,
		})
		if lastErr == nil {
			break
		}
		if ue, ok := lastErr.(helps.UpstreamStatusError); ok {
			logQoderUpstreamErrorDiagnostics(helps.PayloadRequestedModel(opts, req.Model), req.Model, qoderBodyJSON, ue.Code, "application/json", []byte(ue.Msg))
			if ue.Code >= 500 && qoderIsRetryableHTTPStatus(ue.Code) {
				lastErr = statusErr{code: ue.Code, msg: ue.Msg}
				continue
			}
			return resp, statusErr{code: ue.Code, msg: ue.Msg}
		}
		if qoderIsRetryableError(lastErr) {
			continue
		}
		return resp, lastErr
	}

	if lastErr != nil {
		return resp, lastErr
	}

	// Parse SSE response to extract the final completion
	openAIResp, errParse := e.parseQoderSSEToCompletion(data, req.Model)
	if errParse != nil {
		return resp, errParse
	}
	cacheOpenAICompatReasoningTurns(ctx, helps.CaptureOpenAICompatReasoningResponse(openAIResp))
	reporter.Publish(ctx, helps.ParseOpenAIUsage(openAIResp))
	// Ensure usage is recorded even if upstream omits usage metadata.
	reporter.EnsurePublished(ctx)

	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, opts.OriginalRequest, body, openAIResp, &param)
	resp = cliproxyexecutor.Response{Payload: out, Headers: respHeaders}
	return resp, nil
}

// ExecuteStream performs a streaming chat completion request to Qoder.
func (e *QoderExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	body, _, err := e.buildOpenAIStreamBody(req, opts)
	if err != nil {
		return nil, err
	}

	body, err = sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		return nil, fmt.Errorf("qoder executor: failed to set stream_options in payload: %w", err)
	}
	body = qoderRestoreReasoningContent(ctx, body)

	contract := fetchQoderModelContract(ctx, auth, e.cfg, baseModel)

	// Build the Qoder-specific request body
	qoderBody := e.buildQoderRequestBody(body, baseModel, contract)

	url := qoder.ChatBase + qoder.ChatPath + "?" + qoder.ChatQueryExtra
	qoderBodyJSON, errMarshal := json.Marshal(qoderBody)
	if errMarshal != nil {
		return nil, fmt.Errorf("qoder executor: failed to marshal request body: %w", errMarshal)
	}
	logQoderRequestDiagnostics(baseModel, qoderBody, qoderBodyJSON)

	// Build COSY authenticated request (plain JSON for stream)
	httpReq, errReq := e.buildCosyRequest(ctx, auth, url, qoderBodyJSON, true, baseModel, contract)
	if errReq != nil {
		return nil, errReq
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, auth.Attributes)

	helps.RecordUpstreamRequest(ctx, e.cfg, auth, e.Identifier(), http.MethodPost, url, httpReq.Header.Clone(), qoderBodyJSON)

	retryCfg := qoderDefaultRetryConfig()
	var httpResp *http.Response
	var lastErr error
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	streamAttemptStartedAt := time.Now()

	for attempt := 0; attempt < retryCfg.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := qoderCalculateRetryDelay(attempt-1, retryCfg)
			qoderLogRetryAttempt(attempt-1, retryCfg.MaxRetries, lastErr.Error(), delay)
			time.Sleep(delay)
			httpReq, errReq = e.buildCosyRequest(ctx, auth, url, qoderBodyJSON, true, baseModel, contract)
			if errReq != nil {
				return nil, errReq
			}
			util.ApplyCustomHeadersFromAttrs(httpReq, auth.Attributes)
		}

		streamAttemptStartedAt = time.Now()
		reqBodyBytes, errBody := readHTTPRequestBody(httpReq)
		if errBody != nil {
			return nil, errBody
		}
		httpResp, lastErr = helps.DoStream(ctx, e.cfg, helps.UpstreamRequest{
			Provider:       e.Identifier(),
			Auth:           auth,
			Method:         http.MethodPost,
			URL:            url,
			Headers:        httpReq.Header,
			Body:           reqBodyBytes,
			SkipRequestLog: true,
		})
		if lastErr == nil {
			break
		}
		if ue, ok := lastErr.(helps.UpstreamStatusError); ok {
			logQoderUpstreamErrorDiagnostics(helps.PayloadRequestedModel(opts, req.Model), req.Model, qoderBodyJSON, ue.Code, "application/json", []byte(ue.Msg))
			if ue.Code >= 500 && qoderIsRetryableHTTPStatus(ue.Code) {
				lastErr = statusErr{code: ue.Code, msg: ue.Msg}
				continue
			}
			return nil, statusErr{code: ue.Code, msg: ue.Msg}
		}
		if qoderIsRetryableError(lastErr) {
			continue
		}
		return nil, lastErr
	}

	if lastErr != nil {
		return nil, lastErr
	}
	if httpResp == nil {
		return nil, fmt.Errorf("qoder executor: unexpected nil response after retries")
	}

	out := make(chan cliproxyexecutor.StreamChunk, 16)
	go func() {
		defer close(out)
		defer helps.CloseResponseBody(e.Identifier(), httpResp.Body)

		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, 1_048_576) // 1MB
		var param any
		totalSSELines := 0
		totalOpenAIChunks := 0
		totalTranslatedPayloads := 0
		totalContentChars := 0
		totalReasoningChars := 0
		totalToolCallChunks := 0
		lastFinishReason := ""
		var streamErr error

		// Stateful thinking content cleaner to track truncated thinking across chunks
		thinkingCleaner := newQoderThinkingCleaner()
		// Accumulates reasoning/tool-call IDs so thinking-mode follow-up turns
		// can replay reasoning_content back to the upstream.
		reasoningCapture := helps.NewOpenAICompatReasoningStreamCapture()

		for scanner.Scan() {
			line := scanner.Bytes()
			totalSSELines++
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)

			// Parse Qoder SSE format: data:{...} where body contains inner OpenAI chunk
			openAIChunk, errLine := e.extractOpenAIChunkFromSSE(line, req.Model)
			if errLine != nil {
				streamErr = errLine
				break
			}
			if openAIChunk == nil {
				continue
			}
			totalOpenAIChunks++

			if detail, ok := helps.ParseOpenAIStreamUsage(openAIChunk); ok {
				reporter.Publish(ctx, detail)
			}

			chunkJSON := gjson.ParseBytes(openAIChunk)
			if delta := chunkJSON.Get("choices.0.delta"); delta.Exists() {
				totalContentChars += len(delta.Get("content").String())
				totalReasoningChars += len(delta.Get("reasoning_content").String())
				if delta.Get("tool_calls").Exists() {
					totalToolCallChunks++
				}
			}
			if fr := chunkJSON.Get("choices.0.finish_reason").String(); fr != "" && fr != "null" {
				lastFinishReason = fr
			}

			// Clean thinking artifacts, transferring them to reasoning_content.
			openAIChunk, reasoningContent := thinkingCleaner.clean(openAIChunk)
			openAIChunk = qoderMergeReasoningContent(openAIChunk, reasoningContent)
			reasoningCapture.Observe(openAIChunk)

			// Wrap as SSE line for translator
			sseLine := append([]byte("data: "), openAIChunk...)
			chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, body, bytes.Clone(sseLine), &param)
			for i := range chunks {
				if len(chunks[i]) > 0 {
					totalTranslatedPayloads++
				}
				out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}
			}
		}
		errScan := scanner.Err()
		if streamErr == nil {
			streamErr = errScan
		}
		log.Debugf("qoder executor: stream bootstrap diagnostics stage=stream_loop_exit requested_model=%s upstream_model=%s status=%d elapsed_ms=%d sse_lines=%d openai_chunks=%d translated_payloads=%d content_chars=%d reasoning_chars=%d tool_call_chunks=%d finish_reason=%s cleaner_state=%s ctx_err=%s scanner_err=%s stream_err=%s", strings.TrimSpace(requestedModel), strings.TrimSpace(req.Model), httpResp.StatusCode, time.Since(streamAttemptStartedAt).Milliseconds(), totalSSELines, totalOpenAIChunks, totalTranslatedPayloads, totalContentChars, totalReasoningChars, totalToolCallChunks, qoderEmptyDiagnosticValue(lastFinishReason), thinkingCleaner.stateString(), qoderDiagnosticErrString(ctx.Err()), qoderDiagnosticErrString(errScan), qoderDiagnosticErrString(streamErr))
		if streamErr == nil {
			for _, flushChunk := range thinkingCleaner.flushChunks() {
				reasoningCapture.Observe(flushChunk)
				flushLine := append([]byte("data: "), flushChunk...)
				chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, body, bytes.Clone(flushLine), &param)
				for i := range chunks {
					if len(chunks[i]) > 0 {
						totalTranslatedPayloads++
					}
					out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}
				}
			}
			for _, flushChunk := range thinkingCleaner.flushReasoning() {
				reasoningCapture.Observe(flushChunk)
				flushLine := append([]byte("data: "), flushChunk...)
				chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, body, bytes.Clone(flushLine), &param)
				for i := range chunks {
					if len(chunks[i]) > 0 {
						totalTranslatedPayloads++
					}
					out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}
				}
			}
			cacheOpenAICompatReasoningTurns(ctx, reasoningCapture.Finish())
			// Synthesize a terminal finish_reason chunk if the upstream ended
			// cleanly without emitting one. Some Qoder models occasionally
			// close the stream (200 OK) without finish_reason, causing clients
			// to see an incomplete answer with no error signal.
			if lastFinishReason == "" && totalOpenAIChunks > 0 {
				log.Debugf("qoder executor: synthesizing terminal finish_reason chunk | requested_model=%s upstream_model=%s openai_chunks=%d content_chars=%d reasoning_chars=%d", strings.TrimSpace(requestedModel), strings.TrimSpace(req.Model), totalOpenAIChunks, totalContentChars, totalReasoningChars)
				syntheticChunk := []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
				syntheticLine := append([]byte("data: "), syntheticChunk...)
				chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, body, bytes.Clone(syntheticLine), &param)
				for i := range chunks {
					if len(chunks[i]) > 0 {
						totalTranslatedPayloads++
					}
					out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}
				}
			}
			doneChunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, body, []byte("[DONE]"), &param)
			for i := range doneChunks {
				out <- cliproxyexecutor.StreamChunk{Payload: doneChunks[i]}
			}
		} else {
			helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
			reporter.PublishFailure(ctx)
			out <- cliproxyexecutor.StreamChunk{Err: streamErr}
		}
		// Guarantee a usage record exists even if the stream never emitted usage data.
		reporter.EnsurePublished(ctx)
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

// Refresh is a no-op for Qoder since tokens don't expire in the standard OAuth sense.
func (e *QoderExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("qoder executor: refresh called")
	if auth == nil {
		return nil, fmt.Errorf("qoder executor: auth is nil")
	}
	creds := qoderCreds(auth)
	if qoderIsPATAuth(creds, auth) {
		// PAT sessions are re-established via center jobToken exchange on demand.
		qoderClearSession(auth)
		if _, err := e.ensureSession(ctx, auth); err != nil {
			return nil, err
		}
		return auth, nil
	}
	if !qoderIsBrowserDeviceAuth(creds, auth) {
		return auth, nil
	}
	refreshToken := strings.TrimSpace(creds.refreshToken)
	if refreshToken == "" {
		// No device refresh token; keep using the current device token.
		return auth, nil
	}
	authSvc := qoder.NewQoderAuth(nil)
	tokenResp, err := authSvc.RefreshDeviceToken(ctx, refreshToken)
	if err != nil {
		return nil, fmt.Errorf("qoder executor: refresh device token: %w", err)
	}
	deviceToken := tokenResp.AccessToken()
	if deviceToken == "" {
		return nil, fmt.Errorf("qoder executor: refresh device token returned empty token")
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = deviceToken
	auth.Metadata["security_oauth_token"] = deviceToken
	if nextRefresh := strings.TrimSpace(tokenResp.RefreshToken); nextRefresh != "" {
		auth.Metadata["refresh_token"] = nextRefresh
	}
	auth.Metadata["login_method"] = "browser"
	auth.Metadata["login_mode"] = "browser"
	auth.Metadata["auth_method"] = "oauth"
	auth.Metadata["refresh_strategy"] = "device-token"
	if expireUnix := tokenResp.ExpireUnix(); expireUnix > 0 {
		auth.Metadata["expired"] = time.Unix(expireUnix, 0).UTC().Format(time.RFC3339)
		auth.Metadata["expires_at"] = expireUnix
	}
	if refreshExpireUnix := tokenResp.RefreshExpireUnix(); refreshExpireUnix > 0 {
		auth.Metadata["refresh_token_expired"] = time.Unix(refreshExpireUnix, 0).UTC().Format(time.RFC3339)
		auth.Metadata["refresh_token_expires_at"] = refreshExpireUnix
	}
	auth.Metadata["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	// Drop cached machine session so the next request rebuilds COSY fields with the new token.
	delete(auth.Metadata, "machine_token")
	delete(auth.Metadata, "machine_type")
	sharedQoderSessionCache.clear(auth.ID)
	return auth, nil
}

func (e *QoderExecutor) ProbeAuth(ctx context.Context, auth *cliproxyauth.Auth) error {
	if auth == nil {
		return fmt.Errorf("qoder executor: auth is nil")
	}
	if _, err := e.ensureSession(ctx, auth); err != nil {
		return err
	}
	req, err := buildQoderCosyHTTPRequest(ctx, auth, http.MethodGet, qoder.ChatBase+qoder.ModelListPath+"?Encode=1", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cosy-Clienttype", "5")
	resp, err := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 15*time.Second).Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("qoder executor: close probe response body error: %v", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return statusErr{code: resp.StatusCode, msg: strings.TrimSpace(string(body))}
	}
	return nil
}

// CountTokens estimates token count locally using tiktoken, since the Qoder
// API does not expose a dedicated token counting endpoint.
func (e *QoderExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")
	translated := sdktranslator.TranslateRequest(from, to, baseModel, bytes.Clone(req.Payload), false)

	enc, err := helps.TokenizerForModel(baseModel)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("qoder executor: tokenizer init failed: %w", err)
	}

	count, err := helps.CountOpenAIChatTokens(enc, translated)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("qoder executor: token counting failed: %w", err)
	}

	usageJSON := helps.BuildOpenAIUsageJSON(count)
	translatedUsage := sdktranslator.TranslateTokenCount(ctx, to, from, count, usageJSON)
	return cliproxyexecutor.Response{Payload: translatedUsage}, nil
}

// buildQoderRequestBody wraps OpenAI-format messages into the Qoder request envelope.
func (e *QoderExecutor) buildQoderRequestBody(openaiBody []byte, modelKey string, contract qoderModelContract) map[string]any {
	var messages []any
	msgsRaw := gjson.GetBytes(openaiBody, "messages")
	if msgsRaw.Exists() && msgsRaw.IsArray() {
		_ = json.Unmarshal([]byte(msgsRaw.Raw), &messages)
	}
	tools := []any{}
	toolsRaw := gjson.GetBytes(openaiBody, "tools")
	if toolsRaw.Exists() && toolsRaw.IsArray() {
		_ = json.Unmarshal([]byte(toolsRaw.Raw), &tools)
	}
	toolsEnabled := len(tools) > 0

	lastUser := ""
	var rebuiltMessages []any
	if messages != nil {
		// Vision conversations carry the image as an "[image] data:..." text
		// reference inside chat_context.text.text (no separate image field is
		// sent upstream), so an empty latest user turn may fall back to the
		// most recent non-empty user turn only when the conversation carries
		// image content. Text-only conversations stop at the latest user turn
		// even when it is empty, so an old prompt is never resurrected as the
		// current question and re-answered.
		allowLastUserFallback := qoderMessagesHaveImage(messages)
		for i := len(messages) - 1; i >= 0; i-- {
			if m, ok := messages[i].(map[string]any); ok {
				if role, _ := m["role"].(string); role == "user" {
					lastUser = qoderNormalizeMessageText(m)
					if strings.TrimSpace(lastUser) != "" || !allowLastUserFallback {
						break
					}
				}
			}
		}
		for i, msg := range messages {
			m, ok := msg.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if role == "" {
				role = "user"
			}
			text := qoderNormalizeMessageText(m)
			switch role {
			case "user":
				if strings.TrimSpace(text) == "" {
					continue
				}
				rebuiltMessages = append(rebuiltMessages, qoderBuildUserMessage(text))
			case "tool":
				if strings.TrimSpace(text) == "" {
					// A tool result with no content carries no information; skip it
					// rather than emitting a placeholder like "Tool result (name)"
					// that injects an empty-content turn into the conversation.
					continue
				}
				if !toolsEnabled {
					text = qoderRenderToolResult(m, text)
					rebuiltMessages = append(rebuiltMessages, qoderBuildUserMessage(text))
					continue
				}
				toolMsg := qoderBuildStructuredMessage(role, text)
				if name, ok := m["name"].(string); ok && name != "" {
					toolMsg["name"] = name
				}
				if toolCallID, ok := m["tool_call_id"].(string); ok && toolCallID != "" {
					toolMsg["tool_call_id"] = toolCallID
				}
				rebuiltMessages = append(rebuiltMessages, toolMsg)
			default:
				toolCalls, _ := m["tool_calls"].([]any)
				toolCalls = qoderNormalizeToolCalls(toolCalls)
				parsedToolCalls := qoderParseToolCallsText(text)
				if len(toolCalls) == 0 && len(parsedToolCalls) > 0 {
					toolCalls = parsedToolCalls
				}
				if role == "assistant" && len(toolCalls) > 0 {
					if !toolsEnabled {
						text = qoderJoinSections(text, qoderRenderToolCalls(toolCalls))
						toolCalls = nil
					} else if !qoderHasResolvedToolResponse(messages, i) {
						text = qoderSummarizeUnresolvedToolCalls(toolCalls)
						toolCalls = nil
					} else if len(parsedToolCalls) > 0 {
						text = ""
					}
				}
				if strings.TrimSpace(text) == "" && len(toolCalls) == 0 {
					continue
				}
				structured := qoderBuildStructuredMessage(role, text)
				if role == "assistant" {
					// Thinking-mode upstreams reject follow-up turns whose
					// assistant messages lost their reasoning_content.
					if reasoning := qoderMessageReasoningContent(m); reasoning != "" {
						structured["reasoning_content"] = reasoning
					}
				}
				if role == "assistant" && len(toolCalls) > 0 {
					structured["tool_calls"] = toolCalls
				}
				rebuiltMessages = append(rebuiltMessages, structured)
			}
		}
		if len(rebuiltMessages) == 0 && strings.TrimSpace(lastUser) != "" {
			rebuiltMessages = append(rebuiltMessages, qoderBuildUserMessage(lastUser))
		}
	}

	// Qoder's upstream gateway hard-rejects outbound text carrying a
	// third-party agent identity sentence ("You are ZCode, ..."). Neutralize
	// before the latest user text is copied into chat_context and the business
	// name, otherwise the same sentence leaks through those copies.
	if e.qoderIdentityGuardEnabled() {
		hits := helps.NeutralizeQoderIdentityMessages(rebuiltMessages)
		// The latest user turn is part of rebuiltMessages (the empty-history
		// fallback appends it before this guard), so the pass above already
		// counted its sentences. The standalone lastUser copy still must be
		// rewritten for chat_context and the business name, but its hits are
		// only added when no rebuilt message could have covered them.
		if rewritten, n := helps.NeutralizeQoderIdentityText(lastUser); n > 0 {
			lastUser = rewritten
			if len(rebuiltMessages) == 0 {
				hits += n
			}
		}
		if hits > 0 {
			log.Debugf("qoder executor: neutralized %d agent identity sentence(s) in outbound request (upstream 10605 brand gate)", hits)
		}
	}

	modelSource := contract.Source
	if modelSource == "" {
		modelSource = "system"
	}
	isReasoning := contract.IsReasoning
	// Forward the thinking effort resolved by ApplyThinking to the upstream
	// envelope. Qoder accepts a top-level reasoning_effort plus the
	// enable_thinking parameter; effort "none" also disables reasoning in the
	// model config. Without an effort the fields are omitted so the upstream
	// falls back to its own defaults.
	reasoningEffort := qoderValidateReasoningEffort(gjson.GetBytes(openaiBody, "reasoning_effort").String())
	thinkingEnabled := reasoningEffort != "" && reasoningEffort != string(thinking.LevelNone)
	if reasoningEffort == string(thinking.LevelNone) {
		isReasoning = false
	}
	aliyunUserType := contract.AliyunUserType
	if aliyunUserType == "" {
		aliyunUserType = "personal_standard"
	}

	businessName := lastUser
	if len([]rune(businessName)) > 30 {
		businessName = string([]rune(businessName)[:30])
	}

	requestID := uuid.NewString()
	requestSetID := uuid.NewString()
	chatRecordID := uuid.NewString()
	sessionID := uuid.NewString()
	businessID := uuid.NewString()
	if conversationKey := qoderConversationKeyFromPayload(openaiBody); conversationKey != "" {
		chatRecordID = qoderStableConversationID("chat_record", conversationKey)
		sessionID = qoderStableConversationID("session", conversationKey)
		businessID = qoderStableConversationID("business", conversationKey)
	}

	body := map[string]any{
		"request_id":     requestID,
		"request_set_id": requestSetID,
		"chat_record_id": chatRecordID,
		"stream":         true,
		"chat_task":      "FREE_INPUT",
		"chat_context": map[string]any{
			"chatPrompt": "",
			"extra": map[string]any{
				"context":         []any{},
				"modelConfig":     map[string]any{"key": modelKey, "source": modelSource, "is_reasoning": isReasoning},
				"originalContent": map[string]any{"type": "text", "text": lastUser},
			},
			"features":  []any{},
			"imageUrls": nil,
			"text":      map[string]any{"type": "text", "text": lastUser},
		},
		"image_urls":       nil,
		"is_reply":         true, // must be true to match Java
		"is_retry":         false,
		"session_id":       sessionID,
		"code_language":    "",
		"source":           1,
		"version":          "3",
		"chat_prompt":      "",
		"parameters":       map[string]any{"max_tokens": 32768},
		"aliyun_user_type": aliyunUserType,
		"agent_id":         "agent_common",
		"task_id":          "common",
		"messages":         rebuiltMessages,
		"tools":            tools,
		"model_config": map[string]any{
			"key":              modelKey,
			"display_name":     modelKey,
			"model":            "",
			"format":           "openai",
			"is_vl":            false,
			"is_reasoning":     isReasoning,
			"api_key":          "",
			"url":              "",
			"source":           modelSource,
			"max_input_tokens": 180000,
		},
		"business": map[string]any{
			"id":       businessID,
			"type":     "agent_chat_generation",
			"name":     businessName,
			"begin_at": time.Now().UnixMilli(),
		},
	}
	if reasoningEffort != "" {
		body["reasoning_effort"] = reasoningEffort
		body["parameters"] = map[string]any{
			"max_tokens":      32768,
			"enable_thinking": thinkingEnabled,
		}
	}
	return body
}

// qoderValidateReasoningEffort returns the effort value when it is one of the
// discrete levels Qoder understands, otherwise an empty string so no
// reasoning effort fields are sent upstream.
func qoderValidateReasoningEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case "low", "medium", "high", "xhigh", "max", string(thinking.LevelNone):
		return normalized
	default:
		return ""
	}
}

func logQoderRequestDiagnostics(modelKey string, body map[string]any, bodyJSON []byte) {
	messages, _ := body["messages"].([]any)
	tools, _ := body["tools"].([]any)
	roleCounts := map[string]int{}
	totalTextChars := 0
	lastUserChars := 0
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			roleCounts["unknown"]++
			continue
		}
		role, _ := message["role"].(string)
		role = strings.TrimSpace(role)
		if role == "" {
			role = "unknown"
		}
		roleCounts[role]++
		text := qoderNormalizeMessageText(message)
		textChars := len([]rune(text))
		totalTextChars += textChars
		if role == "user" {
			lastUserChars = textChars
		}
	}
	log.Debugf(
		"qoder executor: request diagnostics model=%s messages=%d tools=%d body_bytes=%d text_chars=%d last_user_chars=%d role_counts=%s",
		modelKey,
		len(messages),
		len(tools),
		len(bodyJSON),
		totalTextChars,
		lastUserChars,
		formatQoderRoleCounts(roleCounts),
	)
}

func logQoderUpstreamErrorDiagnostics(requestedModel string, upstreamModel string, bodyJSON []byte, statusCode int, contentType string, responseBody []byte) {
	log.Debugf(
		"qoder executor: upstream error diagnostics status=%d requested_model=%s upstream_model=%s body_bytes=%d error_body=%s",
		statusCode,
		strings.TrimSpace(requestedModel),
		strings.TrimSpace(upstreamModel),
		len(bodyJSON),
		helps.SummarizeErrorBody(contentType, responseBody),
	)
}

func qoderDiagnosticErrString(err error) string {
	if err == nil {
		return "none"
	}
	return strings.TrimSpace(err.Error())
}

func qoderEmptyDiagnosticValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "none"
	}
	return value
}

func formatQoderRoleCounts(roleCounts map[string]int) string {
	if len(roleCounts) == 0 {
		return "none"
	}
	ordered := []string{"system", "user", "assistant", "tool", "unknown"}
	parts := make([]string, 0, len(roleCounts))
	seen := make(map[string]struct{}, len(roleCounts))
	for _, role := range ordered {
		if count := roleCounts[role]; count > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", role, count))
			seen[role] = struct{}{}
		}
	}
	for role, count := range roleCounts {
		if count <= 0 {
			continue
		}
		if _, ok := seen[role]; ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%d", role, count))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

func qoderConversationKeyFromPayload(openaiBody []byte) string {
	if sessionID := strings.TrimSpace(gjson.GetBytes(openaiBody, "session_id").String()); sessionID != "" {
		return sessionID
	}
	if sessionID := strings.TrimSpace(gjson.GetBytes(openaiBody, "metadata.session_id").String()); sessionID != "" {
		return sessionID
	}
	userID := strings.TrimSpace(gjson.GetBytes(openaiBody, "metadata.user_id").String())
	if strings.HasPrefix(userID, "{") {
		if sessionID := strings.TrimSpace(gjson.Get(userID, "session_id").String()); sessionID != "" {
			return sessionID
		}
	}
	return ""
}

func qoderStableConversationID(kind string, conversationKey string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:qoder:"+kind+":"+conversationKey)).String()
}

// qoderRestoreReasoningContent fills missing reasoning_content on assistant
// messages from the shared replay cache so thinking-mode upstreams accept
// follow-up turns even when clients strip reasoning from their history.
func qoderRestoreReasoningContent(ctx context.Context, payload []byte) []byte {
	callerKey := helps.OpenAICompatReasoningCallerKey(ctx)
	updated, _ := helps.RestoreOpenAICompatReasoningContent(payload, func(hasToolCalls bool, toolCallIDs []string, fingerprint string) (string, bool) {
		for _, toolCallID := range toolCallIDs {
			if reasoning, ok := internalcache.GetOpenAICompatReasoningForToolCall(callerKey, toolCallID); ok {
				return reasoning, true
			}
		}
		if fingerprint != "" {
			if reasoning, ok := internalcache.GetOpenAICompatReasoningForContent(callerKey, fingerprint); ok {
				return reasoning, true
			}
		}
		if hasToolCalls {
			return internalcache.GetOpenAICompatLatestReasoning(callerKey)
		}
		return "", false
	})
	return updated
}

func qoderMessageReasoningContent(message map[string]any) string {
	reasoning, ok := message["reasoning_content"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(reasoning)
}

func qoderBuildUserMessage(text string) map[string]any {
	return map[string]any{
		"role":    "user",
		"content": "",
		"contents": []map[string]any{{
			"type": "text",
			"text": text,
		}},
		"response_meta":               qoderBlankResponseMeta(),
		"reasoning_content_signature": "",
	}
}

func qoderBuildStructuredMessage(role string, text string) map[string]any {
	return map[string]any{
		"role":                        role,
		"content":                     text,
		"response_meta":               qoderBlankResponseMeta(),
		"reasoning_content_signature": "",
	}
}

func qoderBlankResponseMeta() map[string]any {
	return map[string]any{
		"id": "",
		"usage": map[string]any{
			"prompt_tokens":     0,
			"completion_tokens": 0,
			"total_tokens":      0,
			"completion_tokens_details": map[string]any{
				"reasoning_tokens": 0,
			},
			"prompt_tokens_details": map[string]any{
				"cached_tokens": 0,
			},
		},
	}
}

func qoderNormalizeMessageText(message map[string]any) string {
	text := qoderNormalizeContent(message["content"])
	if strings.TrimSpace(text) != "" {
		return text
	}
	return qoderNormalizeContent(message["contents"])
}

func qoderNormalizeContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		return qoderNormalizeContentParts(v)
	case []map[string]any:
		return qoderNormalizeContentParts(v)
	case map[string]any:
		return qoderNormalizeContentPart(v)
	default:
		return ""
	}
}

func qoderNormalizeContentParts[T any](items []T) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		part := strings.TrimSpace(qoderNormalizeContentPart(item))
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n\n")
}

func qoderNormalizeContentPart(item any) string {
	switch v := item.(type) {
	case string:
		return v
	case map[string]any:
		if text, ok := v["text"].(string); ok {
			return text
		}
		if typeName, _ := v["type"].(string); typeName == "image_url" || typeName == "input_image" {
			if imageURL, ok := v["image_url"].(map[string]any); ok {
				if rawURL, ok := imageURL["url"].(string); ok && strings.TrimSpace(rawURL) != "" {
					return "[image] " + rawURL
				}
			}
		}
		if nested, ok := v["content"]; ok {
			return qoderNormalizeContent(nested)
		}
	}
	return ""
}

// qoderMessagesHaveImage reports whether any message carries image content,
// either as a structured image_url/input_image part or as a rendered
// "[image] ..." text marker produced for flattened tool results.
func qoderMessagesHaveImage(messages []any) bool {
	for _, msg := range messages {
		m, ok := msg.(map[string]any)
		if !ok {
			continue
		}
		if qoderContentHasImage(m["content"]) || qoderContentHasImage(m["contents"]) {
			return true
		}
	}
	return false
}

func qoderContentHasImage(content any) bool {
	switch v := content.(type) {
	case string:
		return strings.Contains(v, "[image] ") || strings.Contains(v, "data:image/")
	case []any:
		for _, item := range v {
			if qoderContentHasImage(item) {
				return true
			}
		}
	case []map[string]any:
		for _, item := range v {
			if qoderContentHasImage(item) {
				return true
			}
		}
	case map[string]any:
		if typeName, _ := v["type"].(string); typeName == "image_url" || typeName == "input_image" {
			return true
		}
		if nested, ok := v["content"]; ok {
			return qoderContentHasImage(nested)
		}
	}
	return false
}

func qoderRenderToolCalls(toolCalls []any) string {
	data, err := json.Marshal(toolCalls)
	if err != nil {
		return "Tool calls:\n[]"
	}
	return "Tool calls:\n" + string(data)
}

func qoderParseToolCallsText(text string) []any {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "Tool calls:") {
		return nil
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "Tool calls:"))
	if strings.HasPrefix(payload, "```") && strings.HasSuffix(payload, "```") {
		if newline := strings.IndexByte(payload, '\n'); newline >= 0 {
			payload = strings.TrimSpace(payload[newline+1 : len(payload)-3])
		}
	}
	if !strings.HasPrefix(payload, "[") {
		return nil
	}
	var raw []any
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil
	}
	return qoderNormalizeToolCalls(raw)
}

func qoderNormalizeToolCalls(raw []any) []any {
	normalized := make([]any, 0, len(raw))
	for _, item := range raw {
		toolCall, ok := item.(map[string]any)
		if !ok {
			continue
		}
		function, _ := toolCall["function"].(map[string]any)
		name, _ := function["name"].(string)
		arguments := qoderNormalizeToolArguments(function["arguments"])
		if strings.TrimSpace(name) == "" && strings.TrimSpace(arguments) == "" {
			continue
		}
		normalized = append(normalized, map[string]any{
			"id":   strings.TrimSpace(anyToString(toolCall["id"])),
			"type": strings.TrimSpace(anyToString(toolCall["type"])),
			"function": map[string]any{
				"name":      name,
				"arguments": arguments,
			},
		})
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func qoderNormalizeToolArguments(arguments any) string {
	switch v := arguments.(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(data)
	}
}

func anyToString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	default:
		return fmt.Sprint(s)
	}
}

func qoderRenderToolResult(message map[string]any, text string) string {
	name, _ := message["name"].(string)
	toolCallID, _ := message["tool_call_id"].(string)
	var builder strings.Builder
	builder.WriteString("Tool result")
	if strings.TrimSpace(name) != "" {
		builder.WriteString(" (")
		builder.WriteString(name)
		builder.WriteString(")")
	}
	if strings.TrimSpace(toolCallID) != "" {
		builder.WriteString(" [")
		builder.WriteString(toolCallID)
		builder.WriteString("]")
	}
	if strings.TrimSpace(text) != "" {
		builder.WriteString(":\n")
		builder.WriteString(text)
	}
	return builder.String()
}

func qoderHasResolvedToolResponse(messages []any, assistantIndex int) bool {
	message, ok := messages[assistantIndex].(map[string]any)
	if !ok {
		return false
	}
	_, hasStructured := message["tool_calls"].([]any)
	hasToolCalls := hasStructured || len(qoderParseToolCallsText(qoderNormalizeMessageText(message))) > 0
	if !hasToolCalls {
		return false
	}
	for i := assistantIndex + 1; i < len(messages); i++ {
		message, ok := messages[i].(map[string]any)
		if !ok {
			continue
		}
		role, _ := message["role"].(string)
		switch role {
		case "tool":
			return true
		case "assistant", "user", "system":
			return false
		}
	}
	return false
}

func qoderSummarizeUnresolvedToolCalls(toolCalls []any) string {
	names := make([]string, 0, len(toolCalls))
	for _, rawToolCall := range toolCalls {
		toolCall, ok := rawToolCall.(map[string]any)
		if !ok {
			continue
		}
		function, _ := toolCall["function"].(map[string]any)
		name, _ := function["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = "unknown"
		}
		names = append(names, name)
		if len(names) == 6 {
			break
		}
	}
	if len(names) == 0 {
		return "Previously planned but unexecuted tool calls."
	}
	summary := "Previously planned but unexecuted tool calls: " + strings.Join(names, ", ")
	if len(toolCalls) > len(names) {
		summary += fmt.Sprintf(" and %d more", len(toolCalls)-len(names))
	}
	return summary + "."
}

func qoderJoinSections(first string, second string) string {
	if strings.TrimSpace(first) == "" {
		return second
	}
	if strings.TrimSpace(second) == "" {
		return first
	}
	return first + "\n\n" + second
}

func buildQoderCosyHTTPRequest(ctx context.Context, auth *cliproxyauth.Auth, method string, reqURL string, body []byte) (*http.Request, error) {
	creds := qoderCreds(auth)
	if creds.sessionAccessToken == "" {
		return nil, fmt.Errorf("qoder executor: missing session access token")
	}
	if creds.userType == "" {
		creds.userType = "personal_standard"
	}

	encodedBody := ""
	if len(body) > 0 {
		encodedBody = customBase64Encode(body)
		if encodedBody == "" {
			return nil, fmt.Errorf("qoder executor: failed to encode body")
		}
	}

	sigPath := ""
	if _, after, ok := strings.Cut(reqURL, "://"); ok {
		afterScheme := after
		if slashIdx := strings.Index(afterScheme, "/"); slashIdx >= 0 {
			sigPath = afterScheme[slashIdx:]
		}
	}
	if idx := strings.Index(sigPath, "?"); idx >= 0 {
		sigPath = sigPath[:idx]
	}
	if strings.HasPrefix(sigPath, "/algo") {
		sigPath = sigPath[len("/algo"):]
	}

	aesKey := uuid.NewString()[:16]
	identity, _ := json.Marshal(map[string]any{
		"name":                 creds.name,
		"aid":                  creds.uid,
		"uid":                  creds.uid,
		"yx_uid":               "",
		"organization_id":      "",
		"organization_name":    "",
		"user_type":            creds.userType,
		"security_oauth_token": creds.sessionAccessToken,
		"refresh_token":        creds.refreshToken,
		"email":                creds.email,
	})
	info := aesEncryptB64(string(identity), aesKey)
	key := base64.StdEncoding.EncodeToString(rsaEncrypt([]byte(aesKey)))
	timestamp := fmt.Sprintf("%d", time.Now().Unix())
	cosyVersion := qoder.GetCosyVersion()
	// ideVersion is an IDE-plugin field; qodercli leaves it empty and only
	// reports cosyVersion (the CLI version) in the COSY payload.
	payloadJSON, _ := json.Marshal(map[string]any{
		"cosyVersion": cosyVersion,
		"ideVersion":  "",
		"info":        info,
		"requestId":   uuid.NewString(),
		"version":     "v1",
	})
	payloadB64 := base64.StdEncoding.EncodeToString(payloadJSON)
	sigInput := fmt.Sprintf("%s\n%s\n%s\n%s\n%s", payloadB64, key, timestamp, encodedBody, sigPath)
	sigMD5 := fmt.Sprintf("%x", md5.Sum([]byte(sigInput)))
	bodyHash := fmt.Sprintf("%x", md5.Sum([]byte(encodedBody)))

	var requestBody io.Reader
	if encodedBody != "" {
		requestBody = strings.NewReader(encodedBody)
	}
	httpReq, errReq := http.NewRequestWithContext(ctx, method, reqURL, requestBody)
	if errReq != nil {
		return nil, fmt.Errorf("qoder executor: create request: %w", errReq)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept-Encoding", "identity")
	httpReq.Header.Set("Cosy-Version", cosyVersion)
	httpReq.Header.Set("Cosy-Machineid", creds.machineID)
	httpReq.Header.Set("Cosy-Machinetoken", creds.machineToken)
	httpReq.Header.Set("Cosy-Machinetype", creds.machineType)
	httpReq.Header.Set("Cosy-Machineos", "x86_64_linux")
	httpReq.Header.Set("Cosy-Clienttype", "5")
	httpReq.Header.Set("Cosy-Clientip", "169.254.198.161")
	httpReq.Header.Set("Login-Version", "v2")
	httpReq.Header.Set("Cosy-User", creds.uid)
	httpReq.Header.Set("Cosy-Key", key)
	httpReq.Header.Set("Cosy-Date", timestamp)
	httpReq.Header.Set("Cosy-Bodyhash", bodyHash)
	httpReq.Header.Set("Cosy-Bodylength", fmt.Sprintf("%d", len(encodedBody)))
	httpReq.Header.Set("Cosy-Sigpath", sigPath)
	httpReq.Header.Set("Cosy-Data-Policy", "AGREE")
	httpReq.Header.Set("Cosy-Organization-Id", "")
	httpReq.Header.Set("Cosy-Organization-Tags", "")
	httpReq.Header.Set("Authorization", fmt.Sprintf("Bearer COSY.%s.%s", payloadB64, sigMD5))
	// Real qodercli identifies model inference via Cosy-* headers and sends no User-Agent.
	// Setting it to empty suppresses Go's default "Go-http-client/2.0".
	httpReq.Header.Set("User-Agent", "")
	httpReq.Header.Set("X-Request-Id", uuid.NewString())
	return httpReq, nil
}

// buildCosyRequest creates an HTTP request with COSY authentication headers.
func (e *QoderExecutor) buildCosyRequest(ctx context.Context, auth *cliproxyauth.Auth, reqURL string, body []byte, stream bool, modelKey string, contract qoderModelContract) (*http.Request, error) {
	if _, err := e.ensureSession(ctx, auth); err != nil {
		return nil, err
	}
	httpReq, errReq := buildQoderCosyHTTPRequest(ctx, auth, http.MethodPost, reqURL, body)
	if errReq != nil {
		return nil, errReq
	}
	httpReq.Header.Set("x-model-key", modelKey)
	modelSource := contract.Source
	if modelSource == "" {
		modelSource = "system"
	}
	httpReq.Header.Set("x-model-source", modelSource)

	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
		httpReq.Header.Set("Cache-Control", "no-cache")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}

	return httpReq, nil
}

// extractOpenAIChunkFromSSE parses a Qoder SSE line and extracts the inner OpenAI chunk.
// Chunks that only carry usage (no choices) are preserved so stream usage can be published.
// Upstream wrapper errors (statusCodeValue != 200 or error-shaped body) are returned as statusErr.
func (e *QoderExecutor) extractOpenAIChunkFromSSE(line []byte, model string) ([]byte, error) {
	s := string(line)
	if !strings.HasPrefix(s, "data:") {
		return nil, nil
	}
	raw := strings.TrimSpace(s[5:])
	if raw == "" || raw == "[DONE]" {
		return nil, nil
	}

	statusCode := qoderSSEStatusCode(raw)

	// Parse the outer SSE envelope
	outerBody := gjson.Get(raw, "body")
	if !outerBody.Exists() {
		if statusCode != 0 && statusCode != http.StatusOK {
			return nil, newQoderSSEStatusErr(statusCode, raw)
		}
		return nil, nil
	}
	innerRaw := outerBody.String()
	switch {
	case innerRaw == "" || innerRaw == "[DONE]" || innerRaw == "[NOT_EXCEED_QUOTA]":
		return nil, nil
	case strings.HasPrefix(innerRaw, "[EXCEED_QUOTA]"):
		msg := strings.TrimSpace(strings.TrimPrefix(innerRaw, "[EXCEED_QUOTA]"))
		if msg == "" {
			msg = "quota exceeded"
		}
		code := statusCode
		if code == 0 || code == http.StatusOK {
			code = http.StatusTooManyRequests
		}
		return nil, statusErr{code: code, msg: msg}
	case strings.HasPrefix(innerRaw, "[NOTIFICATIONS]"):
		return nil, nil
	}

	if statusCode != 0 && statusCode != http.StatusOK {
		return nil, newQoderSSEStatusErr(statusCode, innerRaw)
	}

	// Parse inner OpenAI chunk
	if !gjson.Valid(innerRaw) {
		return nil, nil
	}
	inner := gjson.Parse(innerRaw)
	hasChoices := inner.Get("choices").Exists()
	hasUsage := hasOpenAIStyleUsageTokenFields(inner.Get("usage"))
	if !hasChoices && !hasUsage {
		if msg := qoderSSEErrorMessage(inner); msg != "" {
			code := statusCode
			if code == 0 || code == http.StatusOK {
				code = http.StatusBadRequest
			}
			return nil, statusErr{code: code, msg: msg}
		}
		return nil, nil
	}

	// Override the model name
	result, err := sjson.Set(innerRaw, "model", model)
	if err != nil {
		return []byte(innerRaw), nil
	}
	return []byte(result), nil
}

// parseQoderSSEToCompletion parses the full SSE response and assembles a non-streaming completion.
// It preserves the last non-empty usage payload from upstream SSE chunks so usage stats work.
func (e *QoderExecutor) parseQoderSSEToCompletion(data []byte, model string) ([]byte, error) {
	var fullContent strings.Builder
	var fullReasoning strings.Builder
	var contentBuffer translatorcommon.ContentBlockTextBuffer
	var finishReason string
	var usageRaw string

	lines := strings.SplitSeq(string(data), "\n")
	for line := range lines {
		chunk, errLine := e.extractOpenAIChunkFromSSE([]byte(strings.TrimSpace(line)), model)
		if errLine != nil {
			return nil, errLine
		}
		if chunk == nil {
			continue
		}
		inner := gjson.ParseBytes(chunk)
		if usageNode := inner.Get("usage"); hasOpenAIStyleUsageTokenFields(usageNode) {
			usageRaw = usageNode.Raw
		}
		if !inner.Get("choices").Exists() {
			continue
		}
		choices := inner.Get("choices").Array()
		if len(choices) == 0 {
			continue
		}
		choice := choices[0]
		delta := choice.Get("delta")
		if delta.Exists() {
			content := contentBuffer.Text(delta.Get("content"))
			fullContent.WriteString(content)
			if reasoning := delta.Get("reasoning_content"); reasoning.Exists() && reasoning.Type == gjson.String {
				fullReasoning.WriteString(reasoning.String())
			}
		}
		if fr := choice.Get("finish_reason").String(); fr != "" && fr != "null" {
			finishReason = fr
		}
	}

	if finishReason == "" {
		finishReason = "stop"
	}
	fullContent.WriteString(contentBuffer.Flush())

	message := map[string]any{
		"role":    "assistant",
		"content": fullContent.String(),
	}
	if reasoning := strings.TrimSpace(fullReasoning.String()); reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	result := map[string]any{
		"id":      "chatcmpl-" + uuid.NewString(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
			},
		},
	}
	out, _ := json.Marshal(result)
	if usageRaw != "" {
		if withUsage, errSet := sjson.SetRawBytes(out, "usage", []byte(usageRaw)); errSet == nil {
			out = withUsage
		}
	}
	return out, nil
}

func qoderSSEStatusCode(raw string) int {
	for _, path := range []string{"statusCodeValue", "status_code_value", "status"} {
		result := gjson.Get(raw, path)
		if !result.Exists() {
			continue
		}
		switch result.Type {
		case gjson.Number:
			return int(result.Int())
		default:
			text := strings.TrimSpace(result.String())
			if text == "" {
				continue
			}
			if n, err := strconv.Atoi(text); err == nil {
				return n
			}
		}
	}
	return 0
}

func qoderSSEErrorMessage(inner gjson.Result) string {
	msg := strings.TrimSpace(firstNonEmptyResult(inner,
		"message",
		"error.message",
		"msg",
		"error",
		"error_message",
	))
	details := strings.TrimSpace(firstNonEmptyResult(inner, "details", "error.details", "detail"))
	code := strings.TrimSpace(firstNonEmptyResult(inner, "code", "error.code", "type", "error.type"))
	switch {
	case msg != "" && details != "" && !strings.Contains(msg, details):
		if code != "" && !strings.Contains(msg, code) {
			return fmt.Sprintf("%s: %s (%s)", msg, details, code)
		}
		return fmt.Sprintf("%s: %s", msg, details)
	case msg != "":
		if code != "" && !strings.Contains(msg, code) {
			return fmt.Sprintf("%s (%s)", msg, code)
		}
		return msg
	case details != "":
		if code != "" {
			return fmt.Sprintf("%s (%s)", details, code)
		}
		return details
	case code != "":
		return code
	default:
		return ""
	}
}

func newQoderSSEStatusErr(statusCode int, raw string) statusErr {
	msg := strings.TrimSpace(raw)
	if gjson.Valid(raw) {
		if parsed := qoderSSEErrorMessage(gjson.Parse(raw)); parsed != "" {
			msg = parsed
		}
	}
	if msg == "" {
		msg = fmt.Sprintf("qoder upstream status %d", statusCode)
	}
	if statusCode <= 0 {
		statusCode = http.StatusBadGateway
	}
	return statusErr{code: statusCode, msg: msg}
}

// hasOpenAIStyleUsageTokenFields reports whether a usage object has countable token fields.
// Kept local so SSE parsers can accept usage-only chunks without importing helps internals.
func hasOpenAIStyleUsageTokenFields(usageNode gjson.Result) bool {
	if !usageNode.Exists() || !usageNode.IsObject() {
		return false
	}
	return usageNode.Get("prompt_tokens").Exists() ||
		usageNode.Get("input_tokens").Exists() ||
		usageNode.Get("completion_tokens").Exists() ||
		usageNode.Get("output_tokens").Exists() ||
		usageNode.Get("total_tokens").Exists() ||
		usageNode.Get("prompt_tokens_details.cached_tokens").Exists() ||
		usageNode.Get("input_tokens_details.cached_tokens").Exists() ||
		usageNode.Get("input_tokens_details.cache_write_tokens").Exists() ||
		usageNode.Get("completion_tokens_details.reasoning_tokens").Exists() ||
		usageNode.Get("output_tokens_details.reasoning_tokens").Exists()
}

func (e *QoderExecutor) ensureSession(ctx context.Context, auth *cliproxyauth.Auth) (qoderCredentials, error) {
	return qoderEnsureSessionWithUpdater(ctx, auth, e.cfg, e.updateAuthMetadata)
}

func qoderEnsureSession(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) (qoderCredentials, error) {
	return qoderEnsureSessionWithUpdater(ctx, auth, cfg, nil)
}

// EnsureQoderSessionAccessToken establishes a usable Qoder session and returns the
// security_oauth_token suitable for OpenAPI Bearer auth (quota, models, etc.).
// PAT credentials are exchanged via center jobToken first; browser device tokens
// are used directly.
func EnsureQoderSessionAccessToken(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) (string, error) {
	creds, err := qoderEnsureSession(ctx, auth, cfg)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(creds.sessionAccessToken)
	if token == "" {
		return "", fmt.Errorf("qoder executor: missing session access token")
	}
	return token, nil
}

func qoderEnsureSessionWithUpdater(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config, updateAuthMetadata func(context.Context, string, map[string]any, []string) error) (qoderCredentials, error) {
	creds, machineIDChanged := qoderNormalizePATMachineIdentity(qoderCreds(auth))
	if machineIDChanged && updateAuthMetadata != nil && auth != nil && strings.TrimSpace(auth.ID) != "" {
		updates := map[string]any{"machine_id": creds.machineID}
		deletes := []string{"security_oauth_token", "refresh_token", "user_type", "machine_token", "machine_type"}
		if err := updateAuthMetadata(ctx, auth.ID, updates, deletes); err != nil {
			return creds, fmt.Errorf("qoder executor: persist PAT machine identity: %w", err)
		}
	}
	if cached, ok := sharedQoderSessionCache.load(auth, creds); ok {
		qoderStoreSession(auth, cached)
		return cached, nil
	}
	if machineIDChanged {
		sharedQoderSessionCache.clear(auth.ID)
	}
	if creds.sessionAccessToken != "" && creds.machineToken != "" && creds.machineType != "" {
		if creds.userType == "" {
			creds.userType = "personal_standard"
		}
		sharedQoderSessionCache.store(auth, creds)
		return creds, nil
	}
	if creds.personalAccessToken == "" && creds.accessToken == "" {
		return creds, fmt.Errorf("qoder executor: missing access token")
	}
	if creds.machineID == "" {
		creds.machineID = uuid.NewString()
	}
	if creds.machineToken == "" {
		creds.machineToken = base64.RawURLEncoding.EncodeToString([]byte(uuid.NewString() + uuid.NewString()))
	}
	if creds.machineType == "" {
		creds.machineType = strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	}

	// Browser device tokens from qodercli OpenAPI are already security_oauth_token
	// values and must not be re-exchanged through center jobToken.
	if qoderIsBrowserDeviceAuth(creds, auth) {
		if creds.sessionAccessToken == "" {
			creds.sessionAccessToken = creds.accessToken
		}
		if creds.userType == "" {
			creds.userType = "personal_standard"
		}
		qoderStoreSession(auth, creds)
		sharedQoderSessionCache.store(auth, creds)
		return creds, nil
	}

	inner := map[string]any{
		"personalToken":      creds.personalAccessToken,
		"securityOauthToken": "",
		"refreshToken":       "",
		"needRefresh":        false,
		"authInfo":           map[string]any{},
	}
	// Legacy non-PAT credentials without browser markers still go through jobToken.
	if creds.personalAccessToken == "" {
		inner["securityOauthToken"] = creds.accessToken
	}
	payloadJSON, err := json.Marshal(inner)
	if err != nil {
		return creds, fmt.Errorf("qoder executor: marshal job token payload: %w", err)
	}
	outerJSON, err := json.Marshal(map[string]any{
		"payload":       string(payloadJSON),
		"encodeVersion": "1",
	})
	if err != nil {
		return creds, fmt.Errorf("qoder executor: marshal job token request: %w", err)
	}
	encodedBody := customBase64Encode(outerJSON)
	if encodedBody == "" {
		return creds, fmt.Errorf("qoder executor: encode job token request body")
	}
	jobTokenURL := qoder.CenterBase + "/algo/api/v3/user/jobToken?Encode=1"
	date := time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
	signature := fmt.Sprintf("%x", md5.Sum([]byte(qoderAppCode+"&"+qoderSecret+"&"+date)))
	headers := make(http.Header)
	headers.Set("cosy-machinetoken", creds.machineToken)
	headers.Set("cosy-machinetype", creds.machineType)
	headers.Set("login-version", "v2")
	headers.Set("appcode", qoderAppCode)
	headers.Set("accept", "application/json")
	headers.Set("accept-encoding", "identity")
	cosyVersion := qoder.GetCosyVersion()
	headers.Set("cosy-version", cosyVersion)
	headers.Set("cosy-clienttype", "5")
	headers.Set("date", date)
	headers.Set("signature", signature)
	headers.Set("content-type", "application/json")
	headers.Set("cosy-machineid", creds.machineID)
	// Token acquisition follows the OAuth/OpenAPI convention: User-Agent "qoder/<version>".
	headers.Set("user-agent", "qoder/"+cosyVersion)

	httpClient := helps.NewProxyAwareHTTPClient(ctx, cfg, auth, 15*time.Second)
	_, respBody, _, errDo := helps.DoJSON(ctx, cfg, helps.UpstreamRequest{
		Provider: "qoder",
		Auth:     auth,
		Method:   http.MethodPost,
		URL:      jobTokenURL,
		Headers:  headers,
		Body:     []byte(encodedBody),
		Client:   httpClient,
	})
	if errDo != nil {
		if ue, ok := errDo.(helps.UpstreamStatusError); ok {
			return creds, fmt.Errorf("qoder executor: exchange job token failed: status %d: %s", ue.Code, strings.TrimSpace(ue.Msg))
		}
		return creds, fmt.Errorf("qoder executor: exchange job token: %w", errDo)
	}
	root := gjson.ParseBytes(respBody)
	creds.sessionAccessToken = strings.TrimSpace(firstNonEmptyResult(root, "securityOauthToken", "security_oauth_token"))
	creds.refreshToken = strings.TrimSpace(firstNonEmptyResult(root, "refreshToken", "refresh_token"))
	creds.userType = strings.TrimSpace(firstNonEmptyResult(root, "userType", "user_type"))
	creds.uid = strings.TrimSpace(firstNonEmptyResult(root, "id", "uid"))
	if creds.uid == "" {
		creds.uid = strings.TrimSpace(firstNonEmptyResult(root, "userId", "user_id"))
	}
	creds.name = strings.TrimSpace(firstNonEmptyResult(root, "name"))
	creds.email = strings.TrimSpace(firstNonEmptyResult(root, "email"))
	if creds.sessionAccessToken == "" {
		return creds, fmt.Errorf("qoder executor: exchange job token missing security oauth token")
	}
	if creds.userType == "" {
		creds.userType = "personal_standard"
	}
	qoderStoreSession(auth, creds)
	sharedQoderSessionCache.store(auth, creds)
	return creds, nil
}

// qoderIsPATAuth reports whether credentials should use the PAT jobToken path.
func qoderIsPATAuth(creds qoderCredentials, auth *cliproxyauth.Auth) bool {
	if strings.TrimSpace(creds.personalAccessToken) != "" {
		return true
	}
	return qoderMetadataEqualsAny(auth, "auth_method", "pat") ||
		qoderMetadataEqualsAny(auth, "login_mode", "pat") ||
		qoderMetadataEqualsAny(auth, "login_method", "token", "pat")
}

// qoderIsBrowserDeviceAuth reports whether credentials are OpenAPI device tokens
// that can be used directly as security_oauth_token.
//
// All non-PAT Qoder credentials follow the qodercli browser device-token model:
// access_token is already a security_oauth_token and must not go through center jobToken.
func qoderIsBrowserDeviceAuth(creds qoderCredentials, auth *cliproxyauth.Auth) bool {
	if qoderIsPATAuth(creds, auth) {
		return false
	}
	return strings.TrimSpace(creds.accessToken) != "" || strings.TrimSpace(creds.sessionAccessToken) != ""
}

func qoderMetadataEqualsAny(auth *cliproxyauth.Auth, key string, values ...string) bool {
	if auth == nil || auth.Metadata == nil || key == "" {
		return false
	}
	raw, ok := auth.Metadata[key]
	if !ok {
		return false
	}
	s, ok := raw.(string)
	if !ok {
		return false
	}
	s = strings.ToLower(strings.TrimSpace(s))
	for _, v := range values {
		if s == strings.ToLower(strings.TrimSpace(v)) {
			return true
		}
	}
	return false
}

func qoderNormalizePATMachineIdentity(creds qoderCredentials) (qoderCredentials, bool) {
	if creds.personalAccessToken == "" {
		return creds, false
	}
	legacyMachineID := qoder.GenerateMachineID("cliproxy", "00:00:00:00:00:00", "server", "x86_64")
	if creds.machineID != "" && creds.machineID != legacyMachineID {
		return creds, false
	}
	machineID := qoder.GeneratePATMachineID(creds.personalAccessToken)
	if machineID == "" || machineID == creds.machineID {
		return creds, false
	}
	creds.machineID = machineID
	creds.sessionAccessToken = ""
	creds.refreshToken = ""
	creds.userType = ""
	creds.machineToken = ""
	creds.machineType = ""
	return creds, true
}

func qoderStoreSession(auth *cliproxyauth.Auth, creds qoderCredentials) {
	if auth == nil {
		return
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["security_oauth_token"] = creds.sessionAccessToken
	auth.Metadata["refresh_token"] = creds.refreshToken
	auth.Metadata["user_type"] = creds.userType
	auth.Metadata["machine_id"] = creds.machineID
	auth.Metadata["machine_token"] = creds.machineToken
	auth.Metadata["machine_type"] = creds.machineType
	if creds.uid != "" {
		auth.Metadata["uid"] = creds.uid
	}
	if creds.name != "" {
		auth.Metadata["name"] = creds.name
	}
	if creds.email != "" {
		auth.Metadata["email"] = creds.email
	}
}

func qoderClearSession(auth *cliproxyauth.Auth) {
	if auth == nil {
		return
	}
	sharedQoderSessionCache.clear(auth.ID)
	if auth.Metadata == nil {
		return
	}
	// Keep browser device access/refresh tokens; only drop session-derived fields.
	// For PAT, security_oauth_token/refresh_token come from jobToken and can be cleared.
	delete(auth.Metadata, "security_oauth_token")
	delete(auth.Metadata, "user_type")
	delete(auth.Metadata, "machine_token")
	delete(auth.Metadata, "machine_type")
	if qoderIsPATAuth(qoderCreds(auth), auth) {
		delete(auth.Metadata, "refresh_token")
	}
}

func qoderIsLoginExpiredResponse(statusCode int, body []byte) bool {
	if statusCode != http.StatusForbidden {
		return false
	}
	root := qoderParseMaybeEncodedJSON(body)
	if strings.TrimSpace(root.Get("code").String()) == "105" {
		return true
	}
	message := strings.TrimSpace(root.Get("message").String())
	if message == "" {
		message = string(body)
	}
	return strings.Contains(strings.ToLower(message), "login expired")
}

// qoderCredentials holds the extracted credentials for Qoder auth.
type qoderCredentials struct {
	accessToken         string
	personalAccessToken string
	sessionAccessToken  string
	refreshToken        string
	userType            string
	uid                 string
	name                string
	email               string
	machineID           string
	machineToken        string
	machineType         string
}

type qoderSessionCache struct {
	mu       sync.RWMutex
	sessions map[string]qoderCredentials
}

func newQoderSessionCache() *qoderSessionCache {
	return &qoderSessionCache{sessions: make(map[string]qoderCredentials)}
}

func (c *qoderSessionCache) load(auth *cliproxyauth.Auth, source qoderCredentials) (qoderCredentials, bool) {
	key := qoderSessionCacheKey(auth)
	if key == "" {
		return qoderCredentials{}, false
	}
	c.mu.RLock()
	cached, ok := c.sessions[key]
	c.mu.RUnlock()
	if !ok || cached.accessToken != source.accessToken || cached.personalAccessToken != source.personalAccessToken {
		return qoderCredentials{}, false
	}
	if source.machineID != "" && cached.machineID != source.machineID {
		return qoderCredentials{}, false
	}
	return cached, true
}

func (c *qoderSessionCache) store(auth *cliproxyauth.Auth, creds qoderCredentials) {
	key := qoderSessionCacheKey(auth)
	if key == "" || creds.sessionAccessToken == "" || creds.machineToken == "" || creds.machineType == "" {
		return
	}
	c.mu.Lock()
	c.sessions[key] = creds
	c.mu.Unlock()
}

func (c *qoderSessionCache) clear(authID string) {
	key := normalizeQoderModelContractCacheKey(authID)
	if key == "" {
		return
	}
	c.mu.Lock()
	delete(c.sessions, key)
	c.mu.Unlock()
}

func qoderSessionCacheKey(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	return normalizeQoderModelContractCacheKey(auth.ID)
}

// qoderCreds extracts credentials from the auth record.
func qoderCreds(a *cliproxyauth.Auth) qoderCredentials {
	var creds qoderCredentials
	if a == nil {
		return creds
	}
	if a.Metadata != nil {
		if v, ok := a.Metadata["access_token"].(string); ok {
			creds.accessToken = v
		}
		if v, ok := a.Metadata["personal_access_token"].(string); ok {
			creds.personalAccessToken = v
		}
		if v, ok := a.Metadata["security_oauth_token"].(string); ok {
			creds.sessionAccessToken = v
		}
		if v, ok := a.Metadata["refresh_token"].(string); ok {
			creds.refreshToken = v
		}
		if v, ok := a.Metadata["user_type"].(string); ok {
			creds.userType = v
		}
		if v, ok := a.Metadata["uid"].(string); ok {
			creds.uid = v
		}
		if v, ok := a.Metadata["name"].(string); ok {
			creds.name = v
		}
		if v, ok := a.Metadata["email"].(string); ok {
			creds.email = v
		}
		if v, ok := a.Metadata["machine_id"].(string); ok {
			creds.machineID = v
		}
		if v, ok := a.Metadata["machine_token"].(string); ok {
			creds.machineToken = v
		}
		if v, ok := a.Metadata["machine_type"].(string); ok {
			creds.machineType = v
		}
	}
	if a.Attributes != nil {
		if creds.accessToken == "" {
			if v := a.Attributes["access_token"]; v != "" {
				creds.accessToken = v
			}
		}
		if creds.personalAccessToken == "" {
			if v := a.Attributes["personal_access_token"]; v != "" {
				creds.personalAccessToken = v
			}
		}
		if creds.uid == "" {
			if v := a.Attributes["uid"]; v != "" {
				creds.uid = v
			}
		}
	}
	if creds.accessToken != "" {
		if decoded, err := url.QueryUnescape(creds.accessToken); err == nil {
			creds.accessToken = decoded
		}
	}
	if creds.personalAccessToken != "" {
		if decoded, err := url.QueryUnescape(creds.personalAccessToken); err == nil {
			creds.personalAccessToken = decoded
		}
	}
	if creds.sessionAccessToken != "" {
		if decoded, err := url.QueryUnescape(creds.sessionAccessToken); err == nil {
			creds.sessionAccessToken = decoded
		}
	}
	if creds.accessToken == "" {
		creds.accessToken = creds.personalAccessToken
	}
	return creds
}

// aesEncryptB64 encrypts plaintext with AES-CBC and returns base64-encoded ciphertext.
func aesEncryptB64(plaintext, keyStr string) string {
	block, err := aes.NewCipher([]byte(keyStr))
	if err != nil {
		log.Errorf("qoder executor: AES cipher creation failed: %v", err)
		return ""
	}
	data := pkcs7Pad([]byte(plaintext), block.BlockSize())
	iv := []byte(keyStr)[:16]
	encrypted := make([]byte, len(data))
	mode := cipher.NewCBCEncrypter(block, iv)
	mode.CryptBlocks(encrypted, data)
	return base64.StdEncoding.EncodeToString(encrypted)
}

// pkcs7Pad pads data to a multiple of blockSize using PKCS#7 padding.
func pkcs7Pad(data []byte, blockSize int) []byte {
	padding := blockSize - len(data)%blockSize
	padtext := bytes.Repeat([]byte{byte(padding)}, padding)
	return append(data, padtext...)
}

// rsaEncrypt encrypts data with the Qoder server public key.
func rsaEncrypt(data []byte) []byte {
	block, _ := pem.Decode([]byte(qoder.ServerPublicKeyPEM))
	if block == nil {
		log.Error("qoder executor: failed to parse PEM block")
		return nil
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		log.Errorf("qoder executor: failed to parse public key: %v", err)
		return nil
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		log.Error("qoder executor: public key is not RSA")
		return nil
	}
	encrypted, err := rsa.EncryptPKCS1v15(rand.Reader, rsaPub, data)
	if err != nil {
		log.Errorf("qoder executor: RSA encryption failed: %v", err)
		return nil
	}
	return encrypted
}

func readHTTPRequestBody(req *http.Request) ([]byte, error) {
	if req == nil || req.Body == nil {
		return nil, nil
	}
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(data))
	if req.GetBody == nil {
		bodyCopy := append([]byte(nil), data...)
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodyCopy)), nil
		}
	}
	return data, nil
}

// qoderThinkingCleaner tracks state across chunks to detect and transfer thinking content.
//
// Some upstream models leak thinking content into the content field. This cleaner
// removes explicit <think>...</think> blocks while preserving normal Markdown.
//
// A marker only counts as a real thinking delimiter at a boundary: the start of
// the stream or right after whitespace. Markers quoted inside visible content
// (inline code, quotes) are answer text — e.g. a model discussing "带
// `<think>` 标签的模型" — and must pass through untouched; stripping them
// used to leave a stray backtick and divert the rest of the answer into
// reasoning_content. Known limitation: inside a real thinking block the first
// "</think>" closes it even when that occurrence is itself a quoted mention
// in the leaked thinking.
type qoderThinkingCleaner struct {
	state             qoderThinkingState
	pendingPrefix     strings.Builder
	pendingThinkClose strings.Builder
	thinkingBuffer    strings.Builder
	// firstVisibleHandled records that the stream-start </think>
	// artifact check already ran on the first visible content, so it applies at most once.
	firstVisibleHandled bool
	// lastVisible is the last rune emitted as visible content (0 before any
	// visible output). Marker boundary checks use it across chunk edges.
	lastVisible rune
	// sawVisibleText records whether any non-whitespace visible content has
	// been emitted. Once set, <think> markers are treated as answer text
	// rather than real thinking delimiters.
	sawVisibleText bool
	// pendingOrphanCloser buffers a partial </think>
	// suffix in normal state to handle cross-chunk split orphan closers.
	pendingOrphanCloser strings.Builder
	pendingChunk        []byte
	pendingPath         string
}

type qoderThinkingState int

const (
	qoderStateNormal qoderThinkingState = iota
	qoderStateInThinkTag
)

func newQoderThinkingCleaner() *qoderThinkingCleaner {
	return &qoderThinkingCleaner{
		state: qoderStateNormal,
	}
}

// clean processes a chunk and returns (cleaned_chunk, reasoning_content).
// The reasoning_content is non-empty when thinking was detected and should be transferred.
func (c *qoderThinkingCleaner) clean(chunk []byte) ([]byte, string) {
	if len(chunk) == 0 || !gjson.ValidBytes(chunk) {
		return chunk, ""
	}

	contentPath, text, ok := qoderChunkContent(chunk)
	if !ok || text == "" {
		return chunk, ""
	}

	c.thinkingBuffer.Reset()
	cleaned, emit := c.processContent(text)

	if !emit {
		result, err := sjson.SetBytes(chunk, contentPath, "")
		if err != nil {
			return chunk, ""
		}
		c.pendingChunk = bytes.Clone(result)
		c.pendingPath = contentPath
		return result, c.thinkingBuffer.String()
	}

	c.pendingChunk = nil
	c.pendingPath = ""
	if cleaned == text {
		return chunk, c.thinkingBuffer.String()
	}

	result, err := sjson.SetBytes(chunk, contentPath, cleaned)
	if err != nil {
		log.Debugf("qoder executor: thinking cleaner: sjson.SetBytes failed: %v", err)
		return chunk, ""
	}
	if c.pendingPrefix.Len() > 0 || c.pendingOrphanCloser.Len() > 0 {
		if pendingTemplate, errSet := sjson.SetBytes(result, contentPath, ""); errSet == nil {
			c.pendingChunk = bytes.Clone(pendingTemplate)
			c.pendingPath = contentPath
		}
	}
	return result, c.thinkingBuffer.String()
}

func qoderChunkContent(chunk []byte) (string, string, bool) {
	contentPath := "choices.0.delta.content"
	content := gjson.GetBytes(chunk, contentPath)
	if !content.Exists() || content.Type != gjson.String {
		contentPath = "choices.0.message.content"
		content = gjson.GetBytes(chunk, contentPath)
		if !content.Exists() || content.Type != gjson.String {
			return "", "", false
		}
	}
	return contentPath, content.String(), true
}

func qoderMergeReasoningContent(chunk []byte, reasoningContent string) []byte {
	if reasoningContent == "" || len(chunk) == 0 || !gjson.ValidBytes(chunk) {
		return chunk
	}

	path := "choices.0.delta.reasoning_content"
	if !gjson.GetBytes(chunk, path).Exists() && gjson.GetBytes(chunk, "choices.0.message").Exists() {
		path = "choices.0.message.reasoning_content"
	}
	existing := gjson.GetBytes(chunk, path).String()
	merged := existing + reasoningContent
	result, err := sjson.SetBytes(chunk, path, merged)
	if err != nil {
		log.Debugf("qoder executor: thinking cleaner: set reasoning_content failed: %v", err)
		return chunk
	}
	return result
}

// flushChunks emits normal content held while waiting for a possible
// cross-chunk marker prefix. Real unterminated <think> content is already
// transferred to reasoning_content as it arrives and is not flushed.
func (c *qoderThinkingCleaner) flushChunks() [][]byte {
	if c.state != qoderStateNormal || c.pendingChunk == nil || c.pendingPath == "" {
		return nil
	}

	pending := c.pendingPrefix.String() + c.pendingOrphanCloser.String()
	c.pendingPrefix.Reset()
	c.pendingOrphanCloser.Reset()
	if pending == "" {
		c.pendingChunk = nil
		c.pendingPath = ""
		return nil
	}

	result, err := sjson.SetBytes(c.pendingChunk, c.pendingPath, pending)
	if err != nil {
		log.Debugf("qoder executor: thinking cleaner: flush pending content failed: %v", err)
		return nil
	}
	c.pendingChunk = nil
	c.pendingPath = ""
	c.trackVisible(pending)
	return [][]byte{result}
}

// flushReasoning emits any trailing </think> prefix that never completed before EOF.
func (c *qoderThinkingCleaner) flushReasoning() [][]byte {
	if c.state != qoderStateInThinkTag {
		return nil
	}
	pending := c.pendingThinkClose.String()
	c.pendingThinkClose.Reset()
	if pending == "" {
		return nil
	}

	payload, err := json.Marshal(map[string]any{
		"choices": []any{
			map[string]any{
				"delta": map[string]any{
					"reasoning_content": pending,
				},
			},
		},
	})
	if err != nil {
		log.Debugf("qoder executor: thinking cleaner: marshal reasoning flush failed: %v", err)
		return nil
	}
	return [][]byte{payload}
}

// processContent handles content based on current state, returns (cleaned_text, should_emit).
func (c *qoderThinkingCleaner) processContent(text string) (string, bool) {
	switch c.state {
	case qoderStateNormal:
		return c.processNormal(text)
	case qoderStateInThinkTag:
		return c.processInThink(text)
	default:
		return text, true
	}
}

// processNormal handles content in normal state.
func (c *qoderThinkingCleaner) processNormal(text string) (cleaned string, emit bool) {
	// Prepend any buffered partial orphan closer from previous chunk.
	orphanPrefix := c.pendingOrphanCloser.String()
	c.pendingOrphanCloser.Reset()
	combined := orphanPrefix + c.pendingPrefix.String() + text
	c.pendingPrefix.Reset()

	defer func() {
		// Runs once, on the first visible output of the stream. Upstream
		// sometimes leaks a stray "</think>" closer without an opener into
		// the first visible content. Strip it so answers don't begin with
		// leaked thinking markers.
		if !emit {
			return
		}
		if !c.firstVisibleHandled {
			cleaned = qoderStripLeadingThinkArtifacts(cleaned)
			emit = cleaned != ""
			// Only mark handled when there is real non-whitespace content;
			// whitespace-only chunks should not consume the one-shot strip.
			if emit && strings.TrimSpace(cleaned) != "" {
				c.firstVisibleHandled = true
			}
		}
		c.trackVisible(cleaned)
	}()

	// Find the first boundary-valid "<think>" opener. After any visible
	// content has been emitted, a "<think>" marker is treated as answer
	// text to avoid diverting code examples or other mid-answer markers
	// into reasoning_content.
	openerIdx := -1
	for search := 0; ; {
		idx := strings.Index(combined[search:], "<think>")
		if idx == -1 {
			break
		}
		idx += search
		if qoderAtOpenerBoundary(combined, idx, c.sawVisibleText) {
			openerIdx = idx
			break
		}
		log.Debugf("qoder executor: thinking cleaner: keeping non-boundary <think> marker as content")
		search = idx + len("<think>")
	}
	if openerIdx != -1 {
		idx := openerIdx
		if endIdx := strings.Index(combined[idx+len("<think>"):], "</think>"); endIdx != -1 {
			endIdx += idx + len("<think>")
			thinkingContent := combined[idx+len("<think>") : endIdx]
			c.thinkingBuffer.WriteString(thinkingContent)
			cleaned := combined[:idx] + combined[endIdx+len("</think>"):]
			return c.processNormal(cleaned)
		}

		c.state = qoderStateInThinkTag
		c.pendingThinkClose.Reset()
		rest := combined[idx+len("<think>"):]
		cleaned, emit := c.processInThink(rest)
		if emit {
			return combined[:idx] + cleaned, idx > 0 || cleaned != ""
		}
		return combined[:idx], idx > 0
	}

	// A partial opener suffix is only a marker candidate at stream start
	// (no non-whitespace visible content emitted yet, and only whitespace
	// precedes the suffix in the current chunk); elsewhere (e.g. inside
	// inline code or after visible content) it is ordinary text and must
	// not be buffered, or the EOF flush would re-inject it at the wrong
	// position.
	if suffix := qoderPartialThinkPrefixSuffix(combined); suffix != "" &&
		qoderAtOpenerBoundary(combined, len(combined)-len(suffix), c.sawVisibleText) {
		emit := strings.TrimSuffix(combined, suffix)
		c.pendingPrefix.WriteString(suffix)
		return emit, emit != ""
	}

	// Buffer a partial </think> suffix that may complete in the next chunk,
	// again only at a marker boundary.
	if suffix := qoderPartialThinkEndSuffix(combined); suffix != "" &&
		qoderAtMarkerBoundary(combined, len(combined)-len(suffix), c.lastVisible) {
		emit := strings.TrimSuffix(combined, suffix)
		c.pendingOrphanCloser.WriteString(suffix)
		return emit, emit != ""
	}

	return combined, true
}

// processInThink handles content inside <think> tags.
func (c *qoderThinkingCleaner) processInThink(text string) (string, bool) {
	combined := c.pendingThinkClose.String() + text
	c.pendingThinkClose.Reset()

	if idx := strings.Index(combined, "</think>"); idx != -1 {
		thinkingContent := combined[:idx]
		c.thinkingBuffer.WriteString(thinkingContent)
		c.state = qoderStateNormal
		remaining := combined[idx+len("</think>"):]
		if remaining == "" {
			return "", false
		}
		return c.processNormal(remaining)
	}

	if suffix := qoderPartialThinkEndSuffix(combined); suffix != "" {
		emit := strings.TrimSuffix(combined, suffix)
		if emit != "" {
			c.thinkingBuffer.WriteString(emit)
		}
		c.pendingThinkClose.WriteString(suffix)
		return "", false
	}

	c.thinkingBuffer.WriteString(combined)
	return "", false
}

// qoderStripLeadingThinkArtifacts removes leftover thinking artifacts from the
// start of the first visible content: stray "</think>" closers that arrived
// without an opener. Whitespace before the artifacts is dropped along with
// them; content without artifacts is returned unchanged.
func qoderStripLeadingThinkArtifacts(text string) string {
	original := text
	for {
		trimmed := strings.TrimLeft(text, " \t\r\n")
		if rest, ok := strings.CutPrefix(trimmed, "</think>"); ok {
			text = rest
			continue
		}
		// No stray "</think>" found — return original text unchanged
		// to preserve legitimate leading whitespace and backticks.
		if text == original {
			return original
		}
		return trimmed
	}
}

// trackVisible records the last rune of emitted visible content so marker
// boundary checks can look across chunk boundaries. It also sets sawVisibleText
// when a non-whitespace rune is emitted, which gates the <think> opener
// boundary check.
func (c *qoderThinkingCleaner) trackVisible(text string) {
	for _, r := range text {
		c.lastVisible = r
		if !unicode.IsSpace(r) {
			c.sawVisibleText = true
		}
	}
}

// stateString returns a diagnostic string describing the cleaner's current
// state for logging purposes.
func (c *qoderThinkingCleaner) stateString() string {
	switch c.state {
	case qoderStateNormal:
		return "normal"
	case qoderStateInThinkTag:
		return "in_think"
	default:
		return "unknown"
	}
}

// qoderAtMarkerBoundary reports whether a think marker starting at idx in s
// sits at the start of the stream or right after whitespace. last is the last
// rune emitted as visible content before this chunk (0 = stream start), used
// when the marker opens the chunk. Markers preceded by other characters —
// backticks, quotes, letters — are quoted mentions inside the answer, not
// real thinking delimiters.
func qoderAtMarkerBoundary(s string, idx int, last rune) bool {
	if idx > 0 {
		r, _ := utf8.DecodeLastRuneInString(s[:idx])
		return unicode.IsSpace(r)
	}
	return last == 0 || unicode.IsSpace(last)
}

// qoderAtOpenerBoundary reports whether a <think> opener starting at idx in s
// is a real thinking delimiter. A real delimiter only occurs before any
// non-whitespace visible content has been emitted (sawVisibleText == false)
// and only whitespace precedes it in the current chunk. After visible text
// starts, a <think> marker is answer text — e.g. inside a fenced code block —
// and treating it as an opener would divert the rest of the answer into
// reasoning_content, making the answer look truncated mid-stream.
func qoderAtOpenerBoundary(s string, idx int, sawVisibleText bool) bool {
	if sawVisibleText {
		return false
	}
	return strings.TrimSpace(s[:idx]) == ""
}

func qoderPartialThinkPrefixSuffix(text string) string {
	const marker = "<think>"
	return qoderPartialMarkerSuffix(text, marker)
}

func qoderPartialThinkEndSuffix(text string) string {
	const marker = "</think>"
	return qoderPartialMarkerSuffix(text, marker)
}

func qoderPartialMarkerSuffix(text, marker string) string {
	max := len(marker) - 1
	if len(text) < max {
		max = len(text)
	}
	for n := max; n > 0; n-- {
		if strings.HasSuffix(text, marker[:n]) {
			return marker[:n]
		}
	}
	return ""
}
