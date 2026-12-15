package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	qwenworkauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qwenwork"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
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
	"golang.org/x/sync/singleflight"
)

// qwenworkSession is a cached MaaS ticket returned by /api/desktop-sessions.
type qwenworkSession struct {
	AccessToken string
	BaseURL     string
	ExpiresAt   time.Time
}

var (
	qwenworkSessionMu    sync.Mutex
	qwenworkSessionCache = map[string]*qwenworkSession{}
	qwenworkSessionGroup singleflight.Group

	// qwenworkValidateOrigin and qwenworkValidateBaseURL enforce the SSRF
	// boundary for credential origins and desktop-sessions MaaS base URLs.
	// They are package-level seams so tests can target a loopback httptest server.
	qwenworkValidateOrigin  = qwenworkauth.ValidateOrigin
	qwenworkValidateBaseURL = func(raw string) (string, error) {
		return qwenworkauth.ValidateUpstreamURL(raw, "")
	}
)

// QwenworkExecutor forwards OpenAI-compatible chat requests to QwenWork's MaaS
// endpoint after exchanging the OAuth login token for a short-lived ticket.
type QwenworkExecutor struct {
	cfg *config.Config
}

// NewQwenworkExecutor creates a new QwenWork executor instance.
func NewQwenworkExecutor(cfg *config.Config) *QwenworkExecutor {
	return &QwenworkExecutor{cfg: cfg}
}

// Identifier returns the provider key handled by this executor.
func (e *QwenworkExecutor) Identifier() string { return qwenworkauth.ProviderID }

// PrepareRequest injects QwenWork credentials into the outgoing request.
func (e *QwenworkExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	token := qwenworkauth.CredentialsFromAuth(auth).Token
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Del("Authorization")
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects credentials and executes a raw HTTP request.
func (e *QwenworkExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("qwenwork executor: request is nil")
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

// Execute performs a non-streaming chat completion request.
func (e *QwenworkExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")

	translated, err := e.preparePayload(req, opts, false)
	if err != nil {
		return resp, err
	}

	httpResp, err := e.doChat(ctx, auth, translated, false)
	if err != nil {
		return resp, err
	}
	defer helps.CloseResponseBody(e.Identifier(), httpResp.Body)

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, 64<<20))
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	reporter.EnsurePublished(ctx)

	body, err = helps.QwenworkFilterCompletionThoughts(body)
	if err != nil {
		return resp, statusErr{code: http.StatusBadGateway, msg: err.Error()}
	}
	body = qwenworkNormalizeResponseModel(body, registry.CleanQwenworkModelName(baseModel))

	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, body, &param)
	return cliproxyexecutor.Response{Payload: out}, nil
}

// ExecuteStream performs a streaming chat completion request.
func (e *QwenworkExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")

	translated, err := e.preparePayload(req, opts, true)
	if err != nil {
		return nil, err
	}

	httpResp, err := e.doChat(ctx, auth, translated, true)
	if err != nil {
		return nil, err
	}

	responseModel := registry.CleanQwenworkModelName(baseModel)
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer helps.CloseResponseBody(e.Identifier(), httpResp.Body)

		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), streamScannerBuffer)
		filter := helps.NewQwenworkThoughtFilter()
		var param any
		for scanner.Scan() {
			line := bytes.Clone(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			trimmed := bytes.TrimSpace(line)
			if detail, ok := helps.ParseOpenAIStreamUsage(trimmed); ok {
				reporter.Publish(ctx, detail)
			}
			filtered, filterErr := filter.FilterSSELine(line)
			if filterErr != nil {
				streamErr := statusErr{code: http.StatusBadGateway, msg: filterErr.Error()}
				reporter.PublishFailure(ctx, streamErr)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
				case <-ctx.Done():
				}
				return
			}
			for _, chunkLine := range filtered {
				chunkLine = qwenworkNormalizeSSELineResponseModel(chunkLine, responseModel)
				chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, chunkLine, &param)
				for _, payload := range chunks {
					select {
					case out <- cliproxyexecutor.StreamChunk{Payload: payload}:
					case <-ctx.Done():
						return
					}
				}
			}
		}
		if pending := filter.FlushSSEChunk(); len(pending) > 0 {
			pending = qwenworkNormalizeSSELineResponseModel(pending, responseModel)
			chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, pending, &param)
			for _, payload := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: payload}:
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
		reporter.EnsurePublished(ctx)
	}()

	return &cliproxyexecutor.StreamResult{
		Headers: httpResp.Header.Clone(),
		Chunks:  out,
	}, nil
}

// Refresh exchanges the refresh token for a fresh login token.
func (e *QwenworkExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("qwenwork executor: refresh called")
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "qwenwork refresh: auth is nil"}
	}
	creds := qwenworkauth.CredentialsFromAuth(auth)
	if creds.AuthKind == "local" {
		// Local client session import is read live; nothing to refresh.
		return auth, nil
	}
	if strings.TrimSpace(creds.RefreshToken) == "" {
		return auth, nil
	}
	origin, errOrigin := qwenworkValidateOrigin(creds.Origin)
	if errOrigin != nil {
		return nil, statusErr{code: http.StatusBadRequest, msg: errOrigin.Error()}
	}
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 30*time.Second)
	authSvc := qwenworkauth.NewAuthWithClient(httpClient)
	authSvc.SetOrigin(origin)
	result, err := authSvc.RefreshToken(ctx, creds.RefreshToken, "")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		var httpErr *qwenworkauth.HTTPStatusError
		if errors.As(err, &httpErr) {
			if httpErr.StatusCode == http.StatusUnauthorized ||
				httpErr.StatusCode == http.StatusForbidden ||
				strings.Contains(strings.ToLower(httpErr.Body), "invalid_grant") {
				return nil, statusErr{code: http.StatusUnauthorized, msg: httpErr.Error()}
			}
			return nil, statusErr{code: httpErr.StatusCode, msg: httpErr.Error()}
		}
		return nil, err
	}
	if oldToken := strings.TrimSpace(creds.Token); oldToken != "" && oldToken != result.Token {
		e.invalidateSession(oldToken)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["token"] = result.Token
	if result.RefreshToken != "" {
		auth.Metadata["refresh_token"] = result.RefreshToken
	}
	if result.ExpiresAt != "" {
		auth.Metadata["expires_at"] = result.ExpiresAt
	}
	if result.RefreshExpiresAt != "" {
		auth.Metadata["refresh_token_expires_at"] = result.RefreshExpiresAt
	}
	nowStr := time.Now().Format(time.RFC3339)
	auth.Metadata["updated_at"] = nowStr
	auth.Metadata["last_refresh"] = nowStr
	if auth.Attributes != nil {
		auth.Attributes["token"] = result.Token
		if result.RefreshToken != "" {
			auth.Attributes["refresh_token"] = result.RefreshToken
		}
	}
	// Keep the storage snapshot in sync so FileTokenStore writes the rotated
	// token instead of the stale login snapshot.
	if storage, ok := auth.Storage.(*qwenworkauth.TokenStorage); ok && storage != nil {
		newStorage := *storage
		newStorage.Token = result.Token
		if result.RefreshToken != "" {
			newStorage.RefreshToken = result.RefreshToken
		}
		if result.ExpiresAt != "" {
			newStorage.ExpiresAt = result.ExpiresAt
		}
		if result.RefreshExpiresAt != "" {
			newStorage.RefreshExpiresAt = result.RefreshExpiresAt
		}
		newStorage.UpdatedAt = nowStr
		newStorage.Metadata = auth.Metadata
		auth.Storage = &newStorage
	}
	auth.NextRefreshAfter = qwenworkauth.NextRefreshAfter(result.ExpiresAt)
	return auth, nil
}

// CountTokens is not offered by the QwenWork API.
func (e *QwenworkExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, fmt.Errorf("qwenwork: count tokens not supported")
}

// preparePayload translates the inbound request to OpenAI chat completions and
// applies thinking configuration.
func (e *QwenworkExecutor) preparePayload(req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) ([]byte, error) {
	thinkingModel := registry.CleanQwenworkModelName(req.Model)
	baseModel := thinking.ParseSuffix(thinkingModel).ModelName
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

	translated, err := thinking.ApplyThinking(translated, thinkingModel, from.String(), qwenworkauth.ProviderID, e.Identifier())
	if err != nil {
		return nil, err
	}
	cleanModel := registry.CleanQwenworkModelName(baseModel)
	if cleanModel != "" {
		if updated, errSet := sjson.SetBytes(translated, "model", cleanModel); errSet == nil {
			translated = updated
		}
	}
	return translated, nil
}

// doChat obtains a MaaS ticket and issues the chat completion request. A
// 401/403 invalidates the cached ticket and retries once before failing.
func (e *QwenworkExecutor) doChat(ctx context.Context, auth *cliproxyauth.Auth, payload []byte, stream bool) (*http.Response, error) {
	creds := qwenworkauth.CredentialsFromAuth(auth)
	origin := strings.TrimRight(strings.TrimSpace(creds.Origin), "/")
	if strings.TrimSpace(creds.Token) == "" || strings.EqualFold(strings.TrimSpace(creds.AuthKind), "local") {
		// Local client session import: read the desktop client login state
		// live on each request instead of persisting a snapshot.
		local, errLocal := qwenworkauth.ReadLocalAuth(creds.AuthDir)
		if errLocal != nil {
			return nil, statusErr{code: http.StatusUnauthorized, msg: "qwenwork: desktop client login state unavailable: " + errLocal.Error()}
		}
		creds.Token = local.Token
		if local.Endpoints.APIOrigin != "" {
			origin = strings.TrimRight(local.Endpoints.APIOrigin, "/")
		}
	}
	if strings.TrimSpace(creds.Token) == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "qwenwork: missing login token"}
	}
	validatedOrigin, errOrigin := qwenworkValidateOrigin(origin)
	if errOrigin != nil {
		return nil, statusErr{code: http.StatusBadRequest, msg: errOrigin.Error()}
	}
	origin = validatedOrigin

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept-Encoding", "identity")
	if stream {
		headers.Set("Accept", "text/event-stream")
		headers.Set("Cache-Control", "no-cache")
	} else {
		headers.Set("Accept", "application/json")
	}
	headerRequest := &http.Request{Header: headers}
	if err := e.PrepareRequest(headerRequest, auth); err != nil {
		return nil, err
	}
	headers = headerRequest.Header

	for attempt := 0; attempt < 2; attempt++ {
		sess, err := e.ensureSession(ctx, auth, creds.Token, origin)
		if err != nil {
			return nil, err
		}
		reqHeaders := headers.Clone()
		reqHeaders.Set("Authorization", "Bearer "+sess.AccessToken)
		url := strings.TrimRight(sess.BaseURL, "/") + "/v1/chat/completions"
		httpResp, err := helps.DoStream(ctx, e.cfg, helps.UpstreamRequest{
			Provider: e.Identifier(),
			Auth:     auth,
			Method:   http.MethodPost,
			URL:      url,
			Headers:  reqHeaders,
			Body:     payload,
		})
		if err != nil {
			var upErr helps.UpstreamStatusError
			if errors.As(err, &upErr) && (upErr.Code == http.StatusUnauthorized || upErr.Code == http.StatusForbidden) {
				e.invalidateSession(creds.Token)
				if attempt == 0 {
					continue
				}
			}
			return nil, toStatusErr(err)
		}
		return httpResp, nil
	}
	return nil, statusErr{code: http.StatusUnauthorized, msg: "qwenwork: upstream authentication failed"}
}

// ensureSession returns a cached MaaS ticket or exchanges the login token for
// a fresh one, deduplicating concurrent mints for the same credential.
func (e *QwenworkExecutor) ensureSession(ctx context.Context, auth *cliproxyauth.Auth, token, origin string) (*qwenworkSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := qwenworkSessionKey(token)
	now := time.Now()
	qwenworkSessionMu.Lock()
	if cached := qwenworkSessionCache[key]; cached != nil && now.Before(cached.ExpiresAt.Add(-60*time.Second)) {
		qwenworkSessionMu.Unlock()
		return cached, nil
	}
	qwenworkSessionMu.Unlock()

	ch := qwenworkSessionGroup.DoChan(key+"|"+origin, func() (any, error) {
		nowCheck := time.Now()
		qwenworkSessionMu.Lock()
		if cached := qwenworkSessionCache[key]; cached != nil && nowCheck.Before(cached.ExpiresAt.Add(-60*time.Second)) {
			qwenworkSessionMu.Unlock()
			return cached, nil
		}
		qwenworkSessionMu.Unlock()

		sess, errMint := e.mintSession(context.WithoutCancel(ctx), auth, token, origin)
		if errMint != nil {
			return nil, errMint
		}
		storeNow := time.Now()
		qwenworkSessionMu.Lock()
		for k, entry := range qwenworkSessionCache {
			if entry == nil || !storeNow.Before(entry.ExpiresAt.Add(-60*time.Second)) {
				delete(qwenworkSessionCache, k)
			}
		}
		const maxSessions = 256
		if _, exists := qwenworkSessionCache[key]; !exists && len(qwenworkSessionCache) >= maxSessions {
			var victim string
			var earliest time.Time
			for k, entry := range qwenworkSessionCache {
				if earliest.IsZero() || entry.ExpiresAt.Before(earliest) {
					victim, earliest = k, entry.ExpiresAt
				}
			}
			delete(qwenworkSessionCache, victim)
		}
		qwenworkSessionCache[key] = sess
		qwenworkSessionMu.Unlock()
		return sess, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		sess, _ := res.Val.(*qwenworkSession)
		return sess, nil
	}
}

func (e *QwenworkExecutor) mintSession(ctx context.Context, auth *cliproxyauth.Auth, token, origin string) (*qwenworkSession, error) {
	// Credential acquisition is bounded; the chat request itself is not.
	mintCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(mintCtx, http.MethodPost, origin+"/api/desktop-sessions", bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json")
	req.Header.Set("accept-encoding", "identity")
	for k, v := range qwenworkauth.ClientHeaders() {
		req.Header.Set(k, v)
	}
	httpClient := helps.NewProxyAwareHTTPClient(mintCtx, e.cfg, auth, 30*time.Second)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: "qwenwork: desktop-sessions request failed: " + err.Error()}
	}
	defer helps.CloseResponseBody(e.Identifier(), resp.Body)
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: "qwenwork: read desktop-sessions response: " + errRead.Error()}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, statusErr{code: resp.StatusCode, msg: qwenworkErrorSnippet(body)}
	}
	var out struct {
		AccessToken string `json:"access_token"`
		BaseURL     string `json:"base_url"`
		ExpiresAtMS int64  `json:"expires_at_ms"`
		TTLMS       int64  `json:"ttl_ms"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: "qwenwork: parse desktop-sessions response: " + err.Error()}
	}
	if out.AccessToken == "" || out.BaseURL == "" {
		return nil, statusErr{code: http.StatusBadGateway, msg: "qwenwork: desktop-sessions returned empty token or base_url"}
	}
	validatedBaseURL, errBase := qwenworkValidateBaseURL(out.BaseURL)
	if errBase != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: "qwenwork: desktop-sessions returned disallowed base_url: " + errBase.Error()}
	}
	exp := time.UnixMilli(out.ExpiresAtMS)
	if out.ExpiresAtMS == 0 {
		exp = time.Now().Add(time.Duration(out.TTLMS) * time.Millisecond)
	}
	return &qwenworkSession{
		AccessToken: out.AccessToken,
		BaseURL:     validatedBaseURL,
		ExpiresAt:   exp,
	}, nil
}

func (e *QwenworkExecutor) invalidateSession(token string) {
	qwenworkSessionMu.Lock()
	delete(qwenworkSessionCache, qwenworkSessionKey(token))
	qwenworkSessionMu.Unlock()
}

func qwenworkSessionKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

func qwenworkErrorSnippet(body []byte) string {
	text := strings.TrimSpace(string(body))
	if len(text) > 600 {
		return text[:600]
	}
	return text
}

// qwenworkNormalizeResponseModel rewrites the top-level model in an
// OpenAI-compatible response to the actual base model without full map
// unmarshaling.
func qwenworkNormalizeResponseModel(payload []byte, model string) []byte {
	if model == "" || len(payload) == 0 {
		return payload
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' || !gjson.ValidBytes(trimmed) {
		return payload
	}
	updated, err := sjson.SetBytes(trimmed, "model", model)
	if err != nil {
		return payload
	}
	return updated
}

// qwenworkNormalizeSSELineResponseModel rewrites JSON data events only.
// Comments, keep-alives, and the terminal [DONE] event pass through unchanged.
func qwenworkNormalizeSSELineResponseModel(line []byte, model string) []byte {
	if model == "" || len(line) == 0 {
		return line
	}
	trimmed := bytes.TrimSpace(line)
	payload, ok := bytes.CutPrefix(trimmed, []byte("data:"))
	if !ok {
		return line
	}
	jsonPart := bytes.TrimSpace(payload)
	if len(jsonPart) == 0 || jsonPart[0] != '{' {
		return line
	}
	updated := qwenworkNormalizeResponseModel(jsonPart, model)
	if bytes.Equal(updated, jsonPart) {
		return line
	}
	ending := []byte{}
	if bytes.HasSuffix(line, []byte("\r\n")) {
		ending = []byte("\r\n")
	} else if bytes.HasSuffix(line, []byte("\n")) {
		ending = []byte("\n")
	}
	return append(append([]byte("data: "), updated...), ending...)
}
