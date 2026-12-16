package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/lobsterai"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// lobsterAIChatPath is the OpenAI-compatible chat endpoint. The upstream
	// mirrors the official client's local proxy path (/v1/chat/completions
	// rewritten to /api/proxy/v1/chat/completions).
	lobsterAIChatPath = "/api/proxy/v1/chat/completions"
	// lobsterAIModelsPath lists the account's available models.
	lobsterAIModelsPath = "/api/models/available"
	// lobsterAIRefreshTimeout bounds credential renewal, which only runs before
	// an upstream connection is established.
	lobsterAIRefreshTimeout = 30 * time.Second
)

// LobsterAIExecutor handles LobsterAI (NetEase Youdao) chat completions.
//
// The upstream is SSE-only: a non-streaming request would return an error, so
// the executor always asks for a stream and aggregates it back into a single
// chat.completion response when the caller did not request streaming.
type LobsterAIExecutor struct {
	provider string
	cfg      *config.Config
}

// NewLobsterAIExecutor creates a new LobsterAI executor instance.
func NewLobsterAIExecutor(cfg *config.Config) *LobsterAIExecutor {
	return &LobsterAIExecutor{provider: lobsterai.ProviderID, cfg: cfg}
}

// Identifier returns the provider key handled by this executor.
func (e *LobsterAIExecutor) Identifier() string { return e.provider }

// PrepareRequest injects LobsterAI credentials and client identity headers.
func (e *LobsterAIExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	creds := lobsterai.CredentialsFromAuth(auth)
	if creds.AccessToken == "" {
		return fmt.Errorf("lobsterai: missing access token")
	}
	req.Header.Set("Authorization", "Bearer "+creds.AccessToken)
	for name, values := range lobsterai.ClientHeaders() {
		for _, value := range values {
			req.Header.Set(name, value)
		}
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects LobsterAI credentials into the request and executes it.
func (e *LobsterAIExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("lobsterai executor: request is nil")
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

// Execute performs a non-streaming request by aggregating the upstream SSE stream.
func (e *LobsterAIExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	translated, from, to, errPrepare := e.preparePayload(req, opts, true)
	if errPrepare != nil {
		return resp, errPrepare
	}

	httpResp, errDo := e.doChat(ctx, auth, translated, true)
	if errDo != nil {
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("lobsterai: failed to close response body: %v", errClose)
		}
	}()

	aggregated, usageDetail, errAggregate := aggregateLobsterAIStream(httpResp.Body, req.Model)
	if errAggregate != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errAggregate)
		return resp, errAggregate
	}
	reporter.Publish(ctx, usageDetail)
	reporter.EnsurePublished(ctx)

	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, aggregated, &param)
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

// ExecuteStream performs a streaming request and forwards upstream SSE frames.
func (e *LobsterAIExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	translated, from, to, errPrepare := e.preparePayload(req, opts, true)
	if errPrepare != nil {
		return nil, errPrepare
	}

	httpResp, errDo := e.doChat(ctx, auth, translated, false)
	if errDo != nil {
		return nil, errDo
	}

	out := make(chan cliproxyexecutor.StreamChunk, 16)
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("lobsterai: failed to close response body: %v", errClose)
			}
		}()

		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), streamScannerBuffer)
		var param any
		emitted := false
		seenDone := false
		sawFinishReason := false
		terminalSeen := false
		pendingEventError := false
		var streamErr error
		// emit forwards one translated payload. A literal [DONE] is dropped
		// because OpenAI-format handlers own the SSE terminator, while
		// terminal events are recorded so a completed stream is not failed again
		// at EOF.
		emit := func(payload []byte) bool {
			payload = bytes.Clone(payload)
			if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
				return true
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Payload: payload}:
			case <-ctx.Done():
				return false
			}
			emitted = true
			if bytes.Contains(payload, []byte(`"type":"message_stop"`)) || bytes.Contains(payload, []byte(`"type":"response.completed"`)) {
				terminalSeen = true
			}
			return true
		}
		for scanner.Scan() {
			line := bytes.Clone(scanner.Bytes())
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			trimmed := bytes.TrimSpace(line)
			forceError, skip := lobsterAIEventHint(trimmed, &pendingEventError)
			if skip {
				continue
			}
			if errFrame := lobsterAIStreamErrorWithHint(trimmed, req.Model, forceError); errFrame != nil {
				log.Warnf("lobsterai: upstream stream error: %v", errFrame)
				streamErr = errFrame
				break
			}
			if detail, ok := helps.ParseOpenAIStreamUsage(trimmed); ok {
				reporter.Publish(ctx, detail)
			}
			if !bytes.HasPrefix(trimmed, []byte("data:")) {
				continue
			}
			payload := bytes.TrimSpace(trimmed[5:])
			if bytes.Equal(payload, []byte("[DONE]")) {
				seenDone = true
			} else if !sawFinishReason && openAICompatChunkHasFinishReason(payload) {
				sawFinishReason = true
			}
			// The terminator must reach the translator: Claude and Responses
			// clients only receive their terminal events (message_stop /
			// response.completed) when the translator observes [DONE].
			chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, trimmed, &param)
			for i := range chunks {
				if !emit(chunks[i]) {
					return
				}
			}
			if seenDone {
				// Upstream may append non-SSE metadata after the terminator.
				break
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			reporter.PublishFailure(ctx)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
			return
		}
		if streamErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
			reporter.PublishFailure(ctx)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
			case <-ctx.Done():
			}
			return
		}
		if !seenDone && !terminalSeen {
			// A relay may close the SSE connection without the terminal [DONE]
			// marker. Once a finish reason was observed the generation is
			// complete, so feed a synthetic terminator through the translator
			// and let it emit the pending terminal events. Without a finish
			// reason the stream is truncated and must fail visibly instead of
			// leaving the downstream stream unterminated.
			if ctx.Err() != nil {
				return
			}
			canFinalize := sawFinishReason
			if from == sdktranslator.FormatOpenAIResponse {
				canFinalize = helps.CanFinalizeResponseStream(param)
			}
			if (from == sdktranslator.FormatClaude || from == sdktranslator.FormatOpenAIResponse) && !canFinalize {
				truncErr := statusErr{code: http.StatusBadGateway, msg: "lobsterai: upstream stream closed before finish_reason"}
				helps.RecordAPIResponseError(ctx, e.cfg, truncErr)
				reporter.PublishFailure(ctx)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: truncErr}:
				case <-ctx.Done():
				}
				return
			}
			chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, []byte("data: [DONE]"), &param)
			for i := range chunks {
				if !emit(chunks[i]) {
					return
				}
			}
		}
		if !emitted {
			log.Warnf("lobsterai: upstream stream closed without payload (status=%d)", httpResp.StatusCode)
		}
		reporter.EnsurePublished(ctx)
	}()

	return &cliproxyexecutor.StreamResult{
		Headers: httpResp.Header.Clone(),
		Chunks:  out,
	}, nil
}

// Refresh rotates the access token and re-reads the account quota signals.
func (e *LobsterAIExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, errors.New("lobsterai executor: auth is nil")
	}
	creds := lobsterai.CredentialsFromAuth(auth)
	if creds.AccessToken == "" && creds.RefreshToken == "" {
		return auth, nil
	}

	refreshCtx := ctx
	if refreshCtx == nil {
		refreshCtx = context.Background()
	}
	refreshCtx, cancel := context.WithTimeout(refreshCtx, lobsterAIRefreshTimeout)
	defer cancel()

	service, errService := e.newService(refreshCtx, auth, creds.BaseURL)
	if errService != nil {
		return auth, errService
	}

	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}

	accessToken := creds.AccessToken
	if creds.RefreshToken != "" {
		payload, errRefresh := service.RefreshAccessToken(refreshCtx, creds.RefreshToken, creds.InstallationUUID, creds.UserID)
		if errRefresh != nil {
			log.Warnf("lobsterai: token refresh failed for %s: %v", auth.ID, errRefresh)
			return auth, errRefresh
		}
		accessToken = payload.AccessToken
		updated.Metadata["access_token"] = payload.AccessToken
		if payload.RefreshToken != "" {
			updated.Metadata["refresh_token"] = payload.RefreshToken
		}
		if expiresAt := lobsterai.FormatExpiresAt(payload.ExpiresAt); expiresAt != "" {
			updated.Metadata["expires_at"] = expiresAt
		}
		if payload.Nickname != "" {
			updated.Metadata["nickname"] = payload.Nickname
			if updated.Attributes == nil {
				updated.Attributes = make(map[string]string)
			}
			updated.Attributes["nickname"] = payload.Nickname
		}
	}

	if fetchedUsage := lobsterai.FetchUsage(refreshCtx, service, accessToken); fetchedUsage != nil {
		updated.Quota = cliproxyauth.QuotaState{
			ObservedAt: time.Now(),
			Signals:    lobsterai.Signals(fetchedUsage),
		}
	}
	return updated, nil
}

// CountTokens is not offered by the LobsterAI API.
func (e *LobsterAIExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, fmt.Errorf("lobsterai: count tokens not supported")
}

// newService builds the LobsterAI auth service bound to the configured proxy.
// An operator-supplied base_url is validated before use so an auth file cannot
// redirect credential traffic at a loopback or private address.
func (e *LobsterAIExecutor) newService(ctx context.Context, auth *cliproxyauth.Auth, baseURL string) (*lobsterai.Service, error) {
	service := lobsterai.NewService(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, lobsterAIRefreshTimeout))
	if strings.TrimSpace(baseURL) == "" {
		return service, nil
	}
	validated, errValidate := lobsterAIValidateBaseURL(baseURL)
	if errValidate != nil {
		return nil, errValidate
	}
	service.SetValidatedServerBaseURL(validated)
	return service, nil
}

// lobsterAIValidateBaseURL guards the credential's upstream override against
// SSRF (http/https only; no loopback, private, or reserved hosts). It is a
// package-level seam so tests can target a loopback httptest server.
var lobsterAIValidateBaseURL = lobsterai.ValidateServerBaseURL

// resolveBaseURL validates the credential's base_url override.
func resolveBaseURL(baseURL string) (string, error) {
	if strings.TrimSpace(baseURL) == "" {
		return lobsterai.DefaultServerBaseURL, nil
	}
	return lobsterAIValidateBaseURL(baseURL)
}

// preparePayload translates the inbound request into the LobsterAI chat format
// and applies reasoning configuration.
func (e *LobsterAIExecutor) preparePayload(req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) ([]byte, sdktranslator.Format, sdktranslator.Format, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")

	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalTranslated := sdktranslator.TranslateRequest(from, to, baseModel, originalPayloadSource, stream)
	translated := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, stream)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	translated = helps.ApplyPayloadConfigWithRoot(e.cfg, baseModel, to.String(), "", translated, originalTranslated, requestedModel, "")

	// The payload is OpenAI-shaped, but reasoning is applied under the
	// lobsterai key so the level set and the "disable means omit" rule match
	// what the upstream accepts (it has no "none" level).
	translated, errThinking := thinking.ApplyThinking(translated, req.Model, from.String(), lobsterai.ProviderID, e.Identifier())
	if errThinking != nil {
		return nil, from, to, errThinking
	}
	translated = applyLobsterAIUpstreamModel(translated, baseModel)
	translated = forceLobsterAIStream(translated)
	translated = normalizeLobsterAIToolChoice(translated)
	return translated, from, to, nil
}

// applyLobsterAIUpstreamModel strips a provider namespace and any thinking
// suffix from the wire model id.
func applyLobsterAIUpstreamModel(payload []byte, model string) []byte {
	baseModel := thinking.ParseSuffix(model).ModelName
	baseModel = strings.TrimPrefix(baseModel, "lobsterai/")
	if strings.TrimSpace(baseModel) == "" {
		return payload
	}
	updated, errSet := sjson.SetBytes(payload, "model", baseModel)
	if errSet != nil {
		return payload
	}
	return updated
}

// forceLobsterAIStream always requests a stream: the upstream rejects
// non-streaming chat requests.
func forceLobsterAIStream(payload []byte) []byte {
	updated, errSet := sjson.SetBytes(payload, "stream", true)
	if errSet != nil {
		return payload
	}
	return updated
}

// normalizeLobsterAIToolChoice drops empty and "none" tool_choice values. The
// upstream rejects them, and translators can emit "none" for clients that
// disabled tool use.
func normalizeLobsterAIToolChoice(payload []byte) []byte {
	choice := gjson.GetBytes(payload, "tool_choice")
	if !choice.Exists() {
		return payload
	}
	switch value := choice.Value(); typed := value.(type) {
	case nil:
		updated, errDelete := sjson.DeleteBytes(payload, "tool_choice")
		if errDelete != nil {
			return payload
		}
		return updated
	case string:
		if strings.EqualFold(strings.TrimSpace(typed), "none") {
			updated := payload
			for _, key := range []string{"tool_choice", "tools", "parallel_tool_calls"} {
				next, errDelete := sjson.DeleteBytes(updated, key)
				if errDelete != nil {
					return payload
				}
				updated = next
			}
			return updated
		}
		if strings.TrimSpace(typed) == "" {
			updated, errDelete := sjson.DeleteBytes(payload, "tool_choice")
			if errDelete != nil {
				return payload
			}
			return updated
		}
	}
	return payload
}

// doChat issues the chat request. Non-2xx responses are classified so the auth
// conductor can react to expired sessions.
//
// Header construction goes through PrepareRequest so the bearer token and client
// identity headers have a single source of truth. helps.DoStream copies the
// supplied headers verbatim and never injects credentials itself, so building
// them here without the Authorization header would send an anonymous request
// that the upstream rejects with its "session expired" error.
func (e *LobsterAIExecutor) doChat(ctx context.Context, auth *cliproxyauth.Auth, payload []byte, expectAggregate bool) (*http.Response, error) {
	creds := lobsterai.CredentialsFromAuth(auth)
	baseURL, errBase := resolveBaseURL(creds.BaseURL)
	if errBase != nil {
		return nil, errBase
	}

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	if expectAggregate {
		headers.Set("Accept", "text/event-stream, application/json")
	} else {
		headers.Set("Accept", "text/event-stream")
	}
	headerRequest := &http.Request{Header: headers}
	if errPrepare := e.PrepareRequest(headerRequest, auth); errPrepare != nil {
		return nil, errPrepare
	}
	headers = headerRequest.Header

	reqCtx := ctx
	if reqCtx == nil {
		reqCtx = context.Background()
	}

	httpResp, errDo := helps.DoStream(reqCtx, e.cfg, helps.UpstreamRequest{
		Provider: e.Identifier(),
		Auth:     auth,
		Method:   http.MethodPost,
		URL:      baseURL + lobsterAIChatPath,
		Headers:  headers,
		Body:     payload,
	})
	if errDo != nil {
		return nil, classifyLobsterAIUpstreamError(errDo)
	}
	return httpResp, nil
}

// lobsterAIHardCreditCooldown is the credential-wide cooldown applied when the
// upstream reports an exhausted credit ledger. Credits are account-scoped, so
// retrying another model on the same credential would fail the same way.
const lobsterAIHardCreditCooldown = 12 * time.Hour

// lobsterAIHardCreditMarkers detect an exhausted credit ledger in error frames
// that omit the business code. Lower-case English and the upstream's Chinese
// messages are both matched.
var lobsterAIHardCreditMarkers = []string{"insufficient credit", "credit exhausted", "out of credit", "payment required", "credit not enough", "not enough credit", "free credits used up", "积分不足", "额度不足", "余额不足", "积分用完", "额度用尽", "没有积分", "积分耗尽", "额度已用完"}
var lobsterAISessionDeadMarkers = []string{"token rejected", "refresh token was rejected", "登录已过期", "未登录", "session expired"}

var lobsterAIRequestMarkers = []string{
	"unknown model", "model not found", "invalid model", "model_not_found",
	"invalid_request", "invalid request", "模型不存在", "模型不可用", "不支持的模型",
}

// lobsterAIStreamError reports a structured upstream error frame. Content frames
// (those carrying choices) are never treated as errors.
func lobsterAIStreamError(line []byte, model string) error {
	return lobsterAIStreamErrorWithHint(line, model, false)
}

// lobsterAIStreamErrorWithHint classifies one SSE line. forceError marks the
// data line that follows an `event: error` frame, which may omit both the
// business code and the error object.
func lobsterAIStreamErrorWithHint(line []byte, model string, forceError bool) error {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || lobsterAIEventIsError(trimmed) {
		return nil
	}
	payload := trimmed
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		payload = bytes.TrimSpace(trimmed[5:])
	}
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return nil
	}
	var code gjson.Result
	message := string(payload)
	explicit := forceError
	if json.Valid(payload) {
		if gjson.GetBytes(payload, "choices").IsArray() {
			return nil
		}
		code = lobsterAIErrorCode(payload)
		message = lobsterAIErrorMessage(payload)
		obj := gjson.GetBytes(payload, "error")
		text := strings.TrimSpace(obj.String())
		hasError := text != "" && text != "false" && text != "null" && text != "{}" && text != "[]" && text != "0"
		if obj.Type == gjson.String && hasError && message == "" {
			message = text
		}
		explicit = explicit || hasError || strings.EqualFold(gjson.GetBytes(payload, "type").String(), "error") || code.Int() != 0
		if !explicit && (code.String() == "0" || strings.EqualFold(gjson.GetBytes(payload, "type").String(), "ping")) {
			return nil
		}
	} else if !forceError {
		return nil
	}
	status, requestScoped, credentialScoped, retryAfter, matched := classifyLobsterAIError(code, message)
	if !matched {
		if !explicit {
			return nil
		}
		status = http.StatusBadGateway
	}
	if message == "" {
		message = string(payload)
	}
	return &lobsterAIStreamErrorValue{
		status:           status,
		message:          message,
		model:            model,
		requestScoped:    requestScoped,
		credentialScoped: credentialScoped,
		retryAfter:       retryAfter,
	}
}

// lobsterAIEventIsError reports an SSE `event: error` line.
func lobsterAIEventHint(line []byte, pending *bool) (force, skip bool) {
	if len(line) == 0 || bytes.HasPrefix(line, []byte("event:")) {
		*pending = lobsterAIEventIsError(line)
		return false, true
	}
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false, false
	}
	force = *pending
	*pending = false
	return force, false
}

func lobsterAIErrorCode(body []byte) gjson.Result {
	code := gjson.GetBytes(body, "code")
	if code.Int() == 0 {
		if inner := gjson.GetBytes(body, "error.code"); inner.String() != "" {
			return inner
		}
	}
	return code
}

func lobsterAIEventIsError(line []byte) bool {
	if !bytes.HasPrefix(line, []byte("event:")) {
		return false
	}
	return bytes.EqualFold(bytes.TrimSpace(line[len("event:"):]), []byte("error"))
}

// lobsterAIErrorMessage extracts the human-readable error text from a frame.
func lobsterAIErrorMessage(payload []byte) string {
	for _, path := range []string{"message", "msg", "error.message", "error_description", "error.type"} {
		if value := strings.TrimSpace(gjson.GetBytes(payload, path).String()); value != "" {
			return value
		}
	}
	return ""
}

// classifyLobsterAIError maps a business code and/or message onto an HTTP
// status. The last return value reports whether anything matched; when it is
// false callers keep the transport status (or fall back to 502 for 200 frames).
func classifyLobsterAIError(code gjson.Result, message string) (status int, requestScoped bool, credentialScoped bool, retryAfter *time.Duration, matched bool) {
	hasCode := code.Exists() && code.Int() != 0
	if hasCode {
		switch code.Int() {
		case 40100, 40101, -1:
			// The user endpoints answer -1 (not logged in) when the credential
			// is not accepted, which the conductor treats as a session failure.
			return http.StatusUnauthorized, false, false, nil, true
		case 40200, 40201, 40202, 41606, 41607, 41608:
			cooldown := lobsterAIHardCreditCooldown
			return http.StatusPaymentRequired, false, true, &cooldown, true
		case 40300:
			// Unsupported model: a deterministic request fault, not an upstream
			// outage. Returning 400 keeps healthy credentials out of rotation.
			return http.StatusBadRequest, true, false, nil, true
		}
	}
	lower := strings.ToLower(message)
	switch strings.ToLower(strings.TrimSpace(code.String())) {
	case "insufficient_credits", "insufficient_balance", "payment_required", "credit_exhausted":
		cooldown := lobsterAIHardCreditCooldown
		return http.StatusPaymentRequired, false, true, &cooldown, true
	case "session_expired", "token_expired":
		return http.StatusUnauthorized, false, false, nil, true
	case "rate_limit_exceeded", "too_many_requests":
		return http.StatusTooManyRequests, false, false, nil, true
	case "model_not_found":
		return http.StatusBadRequest, true, false, nil, true
	}
	if containsLobsterAIMarker(lower, lobsterAISessionDeadMarkers) {
		return http.StatusUnauthorized, false, false, nil, true
	}
	if containsLobsterAIMarker(lower, lobsterAIHardCreditMarkers) {
		cooldown := lobsterAIHardCreditCooldown
		return http.StatusPaymentRequired, false, true, &cooldown, true
	}
	if containsLobsterAIMarker(lower, lobsterAIRequestMarkers) {
		return http.StatusBadRequest, true, false, nil, true
	}
	return 0, false, false, nil, false
}

// containsLobsterAIMarker reports whether the lower-cased message contains one
// of the markers.
func containsLobsterAIMarker(lowerMessage string, markers []string) bool {
	for _, marker := range markers {
		if strings.Contains(lowerMessage, marker) {
			return true
		}
	}
	return false
}

// classifyLobsterAIUpstreamError keeps transport failures intact but upgrades
// body-encoded business errors to their real status (session, credits, request
// fault) so the conductor can cool, rotate, or reject correctly.
func classifyLobsterAIUpstreamError(err error) error {
	if err == nil {
		return nil
	}
	var upstream helps.UpstreamStatusError
	if !errors.As(err, &upstream) {
		return toStatusErr(err)
	}
	converted := statusErr{code: upstream.Code, msg: upstream.Msg, retryAfter: upstream.RetryAfter()}
	body := []byte(strings.TrimSpace(upstream.Msg))
	message := string(body)
	var code gjson.Result
	if json.Valid(body) {
		code = lobsterAIErrorCode(body)
		message = lobsterAIErrorMessage(body)
		if message == "" && gjson.GetBytes(body, "error").Type == gjson.String {
			message = gjson.GetBytes(body, "error").String()
		}
	}
	if upstream.Code == http.StatusTooManyRequests {
		// Only an explicit exhausted-ledger code supersedes a rate limit.
		if status, _, _, _, _ := classifyLobsterAIError(code, ""); status != http.StatusPaymentRequired {
			return converted
		}
	}
	if status, request, credential, delay, matched := classifyLobsterAIError(code, message); matched {
		converted.code = status
		converted.requestScoped = request
		converted.credentialScoped = credential
		if delay != nil && (converted.retryAfter == nil || *delay > *converted.retryAfter) {
			converted.retryAfter = delay
		}
		return converted
	}
	if upstream.Code == http.StatusBadRequest || upstream.Code == http.StatusUnprocessableEntity {
		// A plain 4xx from this upstream is a deterministic request fault; the
		// credential stays healthy and the request is not retried elsewhere.
		converted.requestScoped = true
	}
	return converted
}

type lobsterAIStreamErrorValue struct {
	status           int
	message          string
	model            string
	requestScoped    bool
	credentialScoped bool
	retryAfter       *time.Duration
}

func (e *lobsterAIStreamErrorValue) Error() string {
	return fmt.Sprintf("lobsterai: upstream stream error (status %d): %s", e.status, e.message)
}

// StatusCode implements the status error contract so the conductor can cool the
// credential down when the upstream session expired mid-stream.
func (e *lobsterAIStreamErrorValue) StatusCode() int { return e.status }

// IsRequestScoped reports a deterministic request fault (for example an
// unsupported model) that must not rotate or cool healthy credentials.
func (e *lobsterAIStreamErrorValue) IsRequestScoped() bool { return e.requestScoped }

// IsCredentialScoped reports an account-wide quota failure: every model on the
// credential is affected.
func (e *lobsterAIStreamErrorValue) IsCredentialScoped() bool { return e.credentialScoped }

// RetryAfter carries the hard-credit cooldown to the conductor.
func (e *lobsterAIStreamErrorValue) RetryAfter() *time.Duration { return e.retryAfter }

// aggregateLobsterAIStream folds the upstream SSE stream into one chat.completion.
func aggregateLobsterAIStream(reader interface{ Read([]byte) (int, error) }, model string) ([]byte, usage.Detail, error) {
	var (
		responseID   string
		streamModel  string
		created      int64
		finishReason string
		role         = "assistant"
		content      strings.Builder
		reasoning    strings.Builder
		toolOrder    []int
		toolCalls    = map[int]*lobsterAIToolCall{}
		usageDetail  usage.Detail
		sawFrame     bool
		sawDelta     bool
	)

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), streamScannerBuffer)
	pendingEventError := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		forceError, skip := lobsterAIEventHint(line, &pendingEventError)
		if skip {
			continue
		}
		isDataLine := bytes.HasPrefix(line, []byte("data:"))
		if errFrame := lobsterAIStreamErrorWithHint(line, model, forceError); errFrame != nil {
			return nil, usageDetail, errFrame
		}
		if !isDataLine {
			continue
		}
		payload := bytes.TrimSpace(line[5:])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || !json.Valid(payload) {
			continue
		}
		sawFrame = true
		root := gjson.ParseBytes(payload)
		if responseID == "" {
			responseID = root.Get("id").String()
		}
		if streamModel == "" {
			streamModel = root.Get("model").String()
		}
		if created == 0 {
			created = root.Get("created").Int()
		}
		if detail, ok := helps.ParseOpenAIStreamUsage(line); ok {
			if detail.InputTokens > 0 || detail.OutputTokens > 0 || detail.TotalTokens > 0 {
				usageDetail = detail
			}
		}
		for _, choice := range root.Get("choices").Array() {
			if reason := choice.Get("finish_reason").String(); reason != "" {
				finishReason = reason
			}
			delta := choice.Get("delta")
			// Some compatible servers return a full message instead of incremental deltas.
			if msg := choice.Get("message"); msg.IsObject() && (!delta.IsObject() || len(delta.Map()) == 0) {
				if !sawDelta && reasoning.Len() == 0 && len(toolCalls) == 0 {
					delta = msg
				}
			}
			if roleValue := delta.Get("role").String(); roleValue != "" {
				role = roleValue
			}
			if deltaContent := delta.Get("content").String(); deltaContent != "" {
				content.WriteString(deltaContent)
				sawDelta = true
			}
			reasoning.WriteString(delta.Get("reasoning_content").String())
			for pos, call := range delta.Get("tool_calls").Array() {
				index := pos
				if explicit := call.Get("index"); explicit.Exists() {
					index = int(explicit.Int())
				}
				merged, seen := toolCalls[index]
				if !seen {
					merged = &lobsterAIToolCall{}
					toolCalls[index] = merged
					toolOrder = append(toolOrder, index)
				}
				merged.merge(call)
			}
			// Some upstream chunks put the full message in choices[].message
			// instead of delta; accept it when no delta content arrived.
			if !sawDelta {
				if msgContent := choice.Get("message.content").String(); msgContent != "" {
					content.WriteString(msgContent)
					sawDelta = true
				}
			}
		}
	}
	if errScan := scanner.Err(); errScan != nil {
		return nil, usageDetail, errScan
	}
	if !sawFrame {
		return nil, usageDetail, errors.New("lobsterai: empty upstream response")
	}
	if responseID == "" {
		responseID = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	if created == 0 {
		created = time.Now().Unix()
	}
	if streamModel == "" {
		streamModel = strings.TrimPrefix(thinking.ParseSuffix(model).ModelName, "lobsterai/")
	}
	if finishReason == "" && len(toolOrder) > 0 {
		finishReason = "tool_calls"
	}

	message := map[string]any{"role": role, "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolOrder) > 0 {
		sortIntsAscending(toolOrder)
		calls := make([]map[string]any, 0, len(toolOrder))
		for _, index := range toolOrder {
			calls = append(calls, toolCalls[index].toMap())
		}
		message["tool_calls"] = calls
	}
	if finishReason == "" {
		finishReason = "stop"
	}

	response := map[string]any{
		"id":      responseID,
		"object":  "chat.completion",
		"created": created,
		"model":   streamModel,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
	}
	if usageDetail.InputTokens > 0 || usageDetail.OutputTokens > 0 || usageDetail.TotalTokens > 0 {
		response["usage"] = map[string]any{
			"prompt_tokens":     usageDetail.InputTokens,
			"completion_tokens": usageDetail.OutputTokens,
			"total_tokens":      usageDetail.TotalTokens,
		}
	}
	encoded, errMarshal := json.Marshal(response)
	if errMarshal != nil {
		return nil, usageDetail, fmt.Errorf("lobsterai: encode aggregated response: %w", errMarshal)
	}
	return encoded, usageDetail, nil
}

// lobsterAIToolCall accumulates streamed tool-call fragments by index.
type lobsterAIToolCall struct {
	id        string
	callType  string
	name      string
	arguments strings.Builder
}

func (c *lobsterAIToolCall) merge(delta gjson.Result) {
	if value := delta.Get("id").String(); value != "" {
		c.id = value
	}
	if value := delta.Get("type").String(); value != "" {
		c.callType = value
	}
	if value := delta.Get("function.name").String(); value != "" {
		c.name = value
	}
	c.arguments.WriteString(delta.Get("function.arguments").String())
}

func (c *lobsterAIToolCall) toMap() map[string]any {
	callType := c.callType
	if callType == "" {
		callType = "function"
	}
	return map[string]any{
		"id":   c.id,
		"type": callType,
		"function": map[string]any{
			"name":      c.name,
			"arguments": c.arguments.String(),
		},
	}
}

// sortIntsAscending sorts tool-call indexes so the aggregated call order is stable.
func sortIntsAscending(values []int) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// FetchLobsterAIModels fetches the account's model catalog from the upstream
// /api/models/available endpoint and enriches it with the static catalog's
// metadata. Missing credentials or any fetch failure fall back to the static
// catalog, so registration never loses its baseline model list.
func FetchLobsterAIModels(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) []*registry.ModelInfo {
	static := registry.GetLobsterAIModels()
	creds := lobsterai.CredentialsFromAuth(auth)
	if strings.TrimSpace(creds.AccessToken) == "" {
		log.Debug("lobsterai: no access token, using static model list")
		return static
	}
	service := lobsterai.NewService(helps.NewProxyAwareHTTPClient(ctx, cfg, auth, 0))
	if creds.BaseURL != "" {
		baseURL, errBase := resolveBaseURL(creds.BaseURL)
		if errBase != nil {
			log.Warnf("lobsterai: using static models (invalid base url: %v)", errBase)
			return static
		}
		service.SetValidatedServerBaseURL(baseURL)
	}
	catalog, errCatalog := service.FetchCatalog(ctx, creds.AccessToken)
	if errCatalog != nil {
		if errors.Is(errCatalog, context.Canceled) || errors.Is(errCatalog, context.DeadlineExceeded) {
			log.Warnf("lobsterai: fetch model catalog canceled: %v", errCatalog)
		} else {
			log.Warnf("lobsterai: using static models (catalog fetch failed: %v)", errCatalog)
		}
		return static
	}
	return mergeLobsterAICatalog(catalog, static)
}

// mergeLobsterAICatalog builds model entries from the upstream catalog. Known
// ids (matched case-insensitively) reuse the static entry's metadata while
// keeping the upstream identifier casing; unknown ids get minimal defaults so
// newly added upstream models appear without a code change.
func mergeLobsterAICatalog(catalog []lobsterai.CatalogModel, static []*registry.ModelInfo) []*registry.ModelInfo {
	staticByID := make(map[string]*registry.ModelInfo, len(static))
	for _, model := range static {
		if model == nil || strings.TrimSpace(model.ID) == "" {
			continue
		}
		staticByID[strings.ToLower(model.ID)] = model
	}
	now := time.Now().Unix()
	models := make([]*registry.ModelInfo, 0, len(catalog))
	for _, entry := range catalog {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if known := staticByID[strings.ToLower(id)]; known != nil {
			clone := *known
			clone.ID = id
			clone.Created = now
			if len(known.SupportedEndpoints) > 0 {
				clone.SupportedEndpoints = append([]string(nil), known.SupportedEndpoints...)
			}
			models = append(models, &clone)
			continue
		}
		displayName := entry.Name
		if displayName == "" {
			displayName = id
		}
		models = append(models, &registry.ModelInfo{
			ID:                 id,
			Object:             "model",
			Created:            now,
			OwnedBy:            "lobsterai",
			Type:               "lobsterai",
			DisplayName:        displayName,
			Description:        displayName + " via LobsterAI",
			SupportedEndpoints: []string{"/chat/completions"},
		})
	}
	if len(models) == 0 {
		return static
	}
	return models
}
