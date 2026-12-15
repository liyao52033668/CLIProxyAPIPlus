package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ExecuteStream performs a streaming request to the Antigravity API.
func (e *AntigravityExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}
	if helps.HasResponsesCompactionItem(req.Payload) {
		expanded, errExpand := helps.ExpandAntigravityCompactionCapsules(req.Payload)
		if errExpand != nil {
			return nil, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
		}
		req.Payload = expanded
		if len(opts.OriginalRequest) > 0 {
			expandedOrig, errOrig := helps.ExpandAntigravityCompactionCapsules(opts.OriginalRequest)
			if errOrig == nil {
				opts.OriginalRequest = expandedOrig
			} else {
				opts.OriginalRequest = expanded
			}
		}
	}
	if helps.HasResponsesCompactionTrigger(req.Payload) || helps.HasResponsesCompactionTrigger(opts.OriginalRequest) {
		return e.executeCompactionStream(ctx, auth, req, opts)
	}
	// Pace only an actual outbound attempt (see Execute): after compaction
	// delegation and local payload expansion.
	if err = e.acquireAntigravityPace(ctx, auth); err != nil {
		return nil, err
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	ctx = context.WithValue(ctx, "alt", "")
	if !antigravityCoolingDisabled(auth, e.cfg) {
		if inCooldown, remaining, errCooldown := antigravityIsInShortCooldownRequired(ctx, auth, baseModel, time.Now()); errCooldown != nil {
			return nil, homeKVUnavailableStatusErr(errCooldown)
		} else if inCooldown && !antigravityShouldBypassShortCooldown(ctx, e.cfg) {
			log.Debugf("antigravity executor: auth %s in short cooldown for model %s (%s remaining), returning 429 to switch auth", auth.ID, baseModel, remaining)
			d := remaining
			return nil, statusErr{code: http.StatusTooManyRequests, msg: fmt.Sprintf("auth in short cooldown, %s remaining", remaining), retryAfter: &d}
		}
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("antigravity")

	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	originalPayload, errValidate := validateAntigravityRequestSignatures(ctx, baseModel, from, originalPayload)
	if errValidate != nil {
		return nil, errValidate
	}
	req.Payload = originalPayload
	token, updatedAuth, errToken := e.ensureAccessToken(ctx, auth)
	if errToken != nil {
		return nil, errToken
	}
	if updatedAuth != nil {
		auth = updatedAuth
		reporter.UpdateAccessTokenFingerprint(auth)
	}

	originalTranslated, translated := helps.TranslateRequestPairWithCodexMultiAgentV2(ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, true)

	translated, err = helps.ApplyRequestThinking(translated, req, opts, from.String(), to.String(), e.Identifier())
	if err != nil {
		return nil, err
	}

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	translated = e.obfuscateSensitiveWords(translated)
	translated = sanitizeAntigravityGeminiRequestSignatures(baseModel, translated)
	translated = ensureAntigravityClaudeFunctionCallIDs(baseModel, translated)
	translated, _ = sjson.DeleteBytes(translated, "request.stream")
	reporter.SetTranslatedReasoningEffort(translated, to.String())

	useCredits := cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg)

	baseURL := resolveAntigravityRequestBaseURL(auth)
	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)

	// Credential retry rounds are owned by the conductor. Perform one upstream
	// request per credential so request-retry is not consumed twice.
	requestPayload := translated
	if useCredits {
		if cp := injectEnabledCreditTypes(translated); len(cp) > 0 {
			requestPayload = cp
			helps.MarkCreditsUsed(ctx)
		}
	}
	replayScope := antigravityReasoningReplayScope{}
	if antigravityUsesReasoningReplayCache(baseModel) {
		var errReplay error
		requestPayload, replayScope, errReplay = prepareAntigravityGeminiReasoningReplayPayload(ctx, baseModel, req, opts, requestPayload)
		if errReplay != nil {
			err = errReplay
			return nil, err
		}
	}
	requestPayload = ensureAntigravityGeminiBoundaryUserContent(baseModel, requestPayload)
	// Payload rules stay final: replay restoration happens above, so
	// configured overrides and filters always win over restored replay state.
	requestPayload = helps.ApplyPayloadConfigWithRequest(e.cfg, baseModel, "antigravity", from.String(), "request", requestPayload, originalTranslated, requestedModel, requestPath, opts.Headers)
	httpReq, plainPayload, errReq := e.buildRequestWithPlainBody(ctx, auth, token, baseModel, requestPayload, true, opts.Alt, baseURL, helps.AntigravitySessionIDForAuth(antigravityAuthID(auth), opts.Metadata, req.Metadata))
	if errReq != nil {
		err = errReq
		return nil, err
	}
	refusalKey := helps.FingerprintAntigravityRequest(antigravityAuthID(auth), baseModel, requestPayload)
	if remaining, strikes, blocked := helps.DefaultAntigravity429Guard.Check(refusalKey); blocked {
		err = helps.BuildAntigravityRefusalReplayError(remaining, strikes)
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	httpResp, errDo := doAntigravityRequest(httpClient, httpReq, plainPayload)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		if errors.Is(errDo, context.Canceled) || errors.Is(errDo, context.DeadlineExceeded) {
			return nil, errDo
		}
		err = errDo
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(httpResp.Body)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close response body error: %v", errClose)
		}
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
			if errors.Is(errRead, context.Canceled) || errors.Is(errRead, context.DeadlineExceeded) {
				err = errRead
				return nil, err
			}
			if errCtx := ctx.Err(); errCtx != nil {
				err = errCtx
				return nil, err
			}
			err = errRead
			return nil, err
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
		recordAntigravitySoft429Refusal(refusalKey, httpResp.StatusCode, httpResp.Header, bodyBytes)
		if httpResp.StatusCode == http.StatusTooManyRequests {
			decision := decideAntigravity429WithHeaders(httpResp.Header, bodyBytes)

			switch decision.kind {
			case antigravity429DecisionShortCooldownSwitchAuth:
				closeAntigravityAuthIdleTransports(auth)
				if decision.retryAfter != nil && *decision.retryAfter > 0 && !antigravityCoolingDisabled(auth, e.cfg) {
					if errMarkCooldown := markAntigravityShortCooldownRequired(ctx, auth, baseModel, time.Now(), *decision.retryAfter); errMarkCooldown != nil {
						err = homeKVUnavailableStatusErr(errMarkCooldown)
						return nil, err
					}
					log.Debugf("antigravity executor: short quota cooldown (%s) for model %s recorded", *decision.retryAfter, baseModel)
				}
			case antigravity429DecisionFullQuotaExhausted:
				closeAntigravityAuthIdleTransports(auth)
				if useCredits && antigravityHasExplicitCreditsBalanceExhaustedReason(bodyBytes) && !antigravityCoolingDisabled(auth, e.cfg) {
					markAntigravityCreditsPermanentlyDisabled(auth)
				}
				// No credits logic - just fall through to error return below
			}
		}

		if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, replayScope, httpResp.StatusCode, bodyBytes); errClear != nil {
			// Report the upstream failure rather than the cleanup failure.
			logAntigravityReasoningReplayDegraded(replayScope, "invalidate", errClear)
		}
		recordAntigravityRiskSignal(auth, httpResp.StatusCode, bodyBytes, "")
		err = newAntigravityStatusErrWithHeaders(httpResp.StatusCode, httpResp.Header, bodyBytes)
		return nil, err
	}

	// Stream success
	if useCredits {
		clearAntigravityCreditsFailureState(auth)
	}
	replayAccumulator := newAntigravityReasoningReplayAccumulator(replayScope, requestPayload)
	out := make(chan cliproxyexecutor.StreamChunk)
	go func(resp *http.Response) {
		defer close(out)
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.Errorf("antigravity executor: close response line error: %v", errClose)
			}
		}()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(nil, helps.AntigravityScannerBuffer(baseModel))
		claudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
		var param any
		var pendingJSON []byte
		var terminalDelivered bool
		zeroOutputGuard := helps.NewGeminiZeroOutputStreamGuard(true, responseFormat)
		failZeroOutput := func(finishReason string) {
			// A content-filter finishReason is a property of the request content,
			// not the account: record it for observability but never cool or
			// disable the credential (unlike quota/TOS/suspension).
			if auth != nil && helps.IsAntigravityContentFilterFinishReason(finishReason) {
				helps.RecordAntigravityRiskSignal(auth.ID, helps.AntigravityRiskContentFilter)
			}
			zeroErr := newAntigravityZeroOutputStatusErr(helps.GeminiZeroOutputErrorMessage(responseFormat, finishReason))
			helps.RecordAPIResponseError(ctx, e.cfg, zeroErr)
			reporter.PublishFailure(ctx, zeroErr)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: zeroErr}:
			case <-ctx.Done():
			}
		}
		// emitGuardPayload translates one withheld frame and delivers it downstream.
		emitGuardPayload := func(raw []byte) bool {
			guardChunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, opts.OriginalRequest, translated, bytes.Clone(raw), &param, claudeInputTokens)
			for i := range guardChunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: guardChunks[i]}:
					if len(guardChunks[i]) > 0 {
						zeroOutputGuard.MarkEmitted()
					}
				case <-ctx.Done():
					return false
				}
			}
			return true
		}
		for scanner.Scan() {
			line := scanner.Bytes()
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			if replayAccumulator != nil {
				replayAccumulator.ObserveSSELine(line)
			}

			// Filter usage metadata for all models
			// Only retain usage statistics in the terminal chunk
			line = helps.FilterSSEUsageMetadata(line)

			payload := helps.JSONPayload(line)
			if len(pendingJSON) > 0 {
				// Assemble payloads that were split across SSE lines until a
				// complete JSON document is available.
				trimmedLine := bytes.TrimSpace(line)
				// Skip non-data SSE lines (event:, id:, retry:) to prevent them
				// from corrupting the JSON payload assembly.
				if bytes.HasPrefix(trimmedLine, []byte("event:")) ||
					bytes.HasPrefix(trimmedLine, []byte("id:")) ||
					bytes.HasPrefix(trimmedLine, []byte("retry:")) {
					continue
				}
				if bytes.HasPrefix(trimmedLine, []byte("data:")) {
					trimmedLine = bytes.TrimSpace(trimmedLine[len("data:"):])
				}
				if len(trimmedLine) > 0 {
					pendingJSON = append(pendingJSON, '\n')
					pendingJSON = append(pendingJSON, trimmedLine...)
				}
				if !gjson.ValidBytes(pendingJSON) {
					continue
				}
				payload = pendingJSON
				pendingJSON = nil
			} else if payload != nil && !gjson.ValidBytes(payload) {
				pendingJSON = append([]byte(nil), payload...)
				continue
			}
			if payload == nil {
				continue
			}
			if errorResult := gjson.GetBytes(payload, "error"); errorResult.Exists() {
				// Surface upstream backend error objects as terminal errors
				// instead of translating them into an empty response body.
				statusCode := int(errorResult.Get("code").Int())
				if statusCode < http.StatusBadRequest || statusCode > 599 {
					statusCode = http.StatusBadGateway
				}
				recordAntigravitySoft429Refusal(refusalKey, statusCode, nil, payload)
				helps.RecordAPIResponseError(ctx, e.cfg, newAntigravityStatusErr(statusCode, payload))
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: newAntigravityStatusErr(statusCode, payload)}:
				case <-ctx.Done():
				}
				return
			}
			reporter.ObserveResponseModel(payload)

			if detail, ok := helps.ParseAntigravityStreamUsage(payload); ok {
				reporter.Publish(ctx, detail)
			}

			// An abnormal termination (malformed function call / malformed
			// response) with no visible output is a retryable upstream failure,
			// not an empty successful answer. The guard withholds leading
			// contentless frames so the failure is still reported before the
			// downstream response is committed.
			shells, zeroAction, zeroFinishReason := zeroOutputGuard.Observe(payload)
			if zeroAction == helps.GeminiZeroOutputContinue {
				continue
			}
			if zeroAction == helps.GeminiZeroOutputFailNow || zeroAction == helps.GeminiZeroOutputEmitErrorThenFail {
				if zeroAction == helps.GeminiZeroOutputEmitErrorThenFail {
					errFrame := zeroOutputGuard.AbnormalFrame()
					if len(errFrame) == 0 {
						errFrame = payload
					}
					if !emitGuardPayload(errFrame) {
						return
					}
				}
				failZeroOutput(zeroFinishReason)
				return
			}
			for _, shell := range shells {
				if !emitGuardPayload(shell) {
					return
				}
			}

			payload = e.resolveWebSearchGroundingURLs(ctx, auth, baseURL, token, from, originalPayload, translated, payload)
			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, opts.OriginalRequest, translated, bytes.Clone(payload), &param, claudeInputTokens)
			var isTerminalChunk bool
			if finishReason := gjson.GetBytes(payload, "candidates.0.finishReason"); finishReason.Exists() && strings.TrimSpace(finishReason.String()) != "" {
				isTerminalChunk = true
			} else if finishReason := gjson.GetBytes(payload, "response.candidates.0.finishReason"); finishReason.Exists() && strings.TrimSpace(finishReason.String()) != "" {
				isTerminalChunk = true
			} else if replayAccumulator != nil && replayAccumulator.terminal {
				isTerminalChunk = true
			}
			if !isTerminalChunk {
				for _, chunk := range chunks {
					for _, cLine := range bytes.Split(chunk, []byte("\n")) {
						trimmed := bytes.TrimSpace(cLine)
						if bytes.Equal(trimmed, []byte("data: [DONE]")) || bytes.Equal(trimmed, []byte("[DONE]")) {
							isTerminalChunk = true
							break
						}
						cPayload := helps.JSONPayload(cLine)
						if len(cPayload) == 0 {
							continue
						}
						cType := gjson.GetBytes(cPayload, "type").String()
						if cType == "response.completed" || cType == "message_stop" {
							isTerminalChunk = true
							break
						}
						if finishReason := gjson.GetBytes(cPayload, "choices.0.finish_reason"); finishReason.Exists() && strings.TrimSpace(finishReason.String()) != "" {
							isTerminalChunk = true
							break
						}
					}
					if isTerminalChunk {
						break
					}
				}
			}
			if isTerminalChunk {
				terminalDelivered = true
			}
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
					if len(chunks[i]) > 0 {
						zeroOutputGuard.MarkEmitted()
					}
				case <-ctx.Done():
					return
				}
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			// A client disconnect after the terminal chunk already delivered a
			// complete response: settle usage instead of reporting a failure.
			if errors.Is(errScan, context.Canceled) && ctx.Err() != nil && terminalDelivered {
				reporter.EnsurePublished(ctx)
				return
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			reporter.PublishFailure(ctx, errScan)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
		} else {
			// Only a clean end of stream may produce a synthetic terminal event.
			// Translating [DONE] after a read error would report a truncated
			// stream as a successful completion. A clean EOF is a normal end
			// even without finishReason: real Antigravity tool-call streams
			// end that way (see antigravityNoFinishReasonSSE).
			if ctx.Err() == nil && zeroOutputGuard.HasAbnormalFinish() {
				_, zeroAction, zeroFinishReason := zeroOutputGuard.Finalize()
				if zeroAction == helps.GeminiZeroOutputEmitErrorThenFail {
					errFrame := zeroOutputGuard.AbnormalFrame()
					if len(errFrame) == 0 {
						errFrame = []byte("[DONE]")
					}
					if !emitGuardPayload(errFrame) {
						return
					}
				}
				failZeroOutput(zeroFinishReason)
				return
			}
			// Flush frames the guard withheld while waiting for content.
			if shells, zeroAction, _ := zeroOutputGuard.Finalize(); zeroAction == helps.GeminiZeroOutputEmit {
				for _, shell := range shells {
					if !emitGuardPayload(shell) {
						return
					}
				}
			}
			tail := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, opts.OriginalRequest, translated, []byte("[DONE]"), &param, claudeInputTokens)
			for i := range tail {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: tail[i]}:
				case <-ctx.Done():
					return
				}
			}
			if replayAccumulator != nil {
				replayAccumulator.Commit(ctx)
			}
			reporter.EnsurePublished(ctx)
		}
	}(httpResp)
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func (e *AntigravityExecutor) executeCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	payload := req.Payload
	if len(payload) == 0 && len(opts.OriginalRequest) > 0 {
		payload = opts.OriginalRequest
	}
	summaryPayload := helps.PrepareAntigravityCompactionSummaryPayload(payload, baseModel)

	summaryReq := cliproxyexecutor.Request{
		Model:    req.Model,
		Payload:  summaryPayload,
		Metadata: req.Metadata,
	}
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse

	summaryResp, errSummary := e.Execute(ctx, auth, summaryReq, summaryOpts)
	if errSummary != nil {
		return nil, errSummary
	}

	summaryText, errExtract := helps.ExtractAntigravitySummaryText(summaryResp.Payload)
	if errExtract != nil {
		return nil, fmt.Errorf("extract summary: %w", errExtract)
	}
	capsule, errSeal := helps.SealAntigravityCompaction(summaryText, baseModel)
	if errSeal != nil {
		return nil, fmt.Errorf("seal compaction capsule: %w", errSeal)
	}

	inputTokens := int(gjson.GetBytes(summaryResp.Payload, "usage.input_tokens").Int())
	outputTokens := int(gjson.GetBytes(summaryResp.Payload, "usage.output_tokens").Int())
	totalTokens := int(gjson.GetBytes(summaryResp.Payload, "usage.total_tokens").Int())
	if totalTokens == 0 && inputTokens == 0 {
		usage := helps.ParseOpenAIUsage(summaryResp.Payload)
		inputTokens = int(usage.InputTokens)
		outputTokens = int(usage.OutputTokens)
		totalTokens = int(usage.TotalTokens)
	}

	chunks := helps.BuildAntigravityCompactionStreamChunks(baseModel, capsule, inputTokens, outputTokens, totalTokens)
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

	return &cliproxyexecutor.StreamResult{
		Headers: headers,
		Chunks:  out,
	}, nil
}
