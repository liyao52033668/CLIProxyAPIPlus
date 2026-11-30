package auth

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

func newUpstreamAttemptContext(ctx context.Context) context.Context {
	return internallogging.WithFreshResponseHeadersHolder(ctx)
}

func (m *Manager) RegisterExecutor(executor ProviderExecutor) {
	if executor == nil {
		return
	}
	provider := strings.TrimSpace(executor.Identifier())
	if provider == "" {
		return
	}

	var replaced ProviderExecutor
	m.mu.Lock()
	replaced = m.executors[provider]
	m.executors[provider] = executor
	m.mu.Unlock()

	if replaced == nil || replaced == executor {
		return
	}
	if sharer, ok := replaced.(ExecutionSessionSharer); ok && sharer != nil && sharer.SharesExecutionSessionsWith(executor) {
		return
	}
	if closer, ok := replaced.(ExecutionSessionCloser); ok && closer != nil {
		closer.CloseExecutionSession(CloseAllExecutionSessionsID)
	}
}

// UnregisterExecutor removes the executor associated with the provider key.
func (m *Manager) UnregisterExecutor(provider string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return
	}
	m.mu.Lock()
	delete(m.executors, provider)
	m.mu.Unlock()
}

// Register inserts a new auth entry into the manager.
func (m *Manager) Register(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth == nil {
		return nil, nil
	}
	if auth.ID == "" {
		auth.ID = uuid.NewString()
	}
	auth.EnsureIndex()
	auth.ClearFileSnapshot()
	auth.Generation++
	authClone := auth.Clone()
	m.mu.Lock()
	m.auths[auth.ID] = authClone
	// Snapshot before unlocking: MarkResult mutates the published auth in place.
	var schedulerSnapshot *Auth
	if m.scheduler != nil {
		schedulerSnapshot = authClone.Clone()
	}
	m.mu.Unlock()
	m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	if m.scheduler != nil {
		m.scheduler.upsertAuth(schedulerSnapshot)
	}
	m.structuralEpoch.Add(1)
	if authClone.Disabled || authClone.Status == StatusDisabled {
		m.removeRefreshSchedule(auth.ID)
	} else {
		m.queueRefreshReschedule(auth.ID)
	}
	// Persist failures stay non-fatal, but must not be silent: a restart would
	// lose the credential that only exists in memory.
	if errPersist := m.persist(ctx, auth); errPersist != nil {
		log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("failed to persist registered auth %s (%s): %v", auth.Provider, auth.ID, errPersist)
	}
	m.hook.OnAuthRegistered(ctx, auth.Clone())
	return auth.Clone(), nil
}

// UpdatePreparedAuth atomically merges request preparation results into the latest runtime auth
// under the manager lock, preserving concurrent modifications without modifying refresh lifecycle fields.
func (m *Manager) UpdatePreparedAuth(ctx context.Context, base, updated *Auth) (*Auth, error) {
	return m.updateMerged(ctx, base, updated, false, updateModePrepare)
}

// UpdateRefreshedAuth atomically merges refresh results into the latest runtime auth
// under the manager lock, preserving concurrent modifications (proxy_url, notes, weights, etc.).
func (m *Manager) UpdateRefreshedAuth(ctx context.Context, base, updated *Auth) (*Auth, error) {
	return m.updateMerged(ctx, base, updated, false, updateModeRefresh)
}

// Update replaces an existing auth entry and notifies hooks.
func (m *Manager) Update(ctx context.Context, auth *Auth) (*Auth, error) {
	return m.update(ctx, auth, false)
}

func (m *Manager) update(ctx context.Context, auth *Auth, requireActive bool) (*Auth, error) {
	return m.updateMerged(ctx, nil, auth, requireActive, updateModeReplace)
}

func (m *Manager) updateMerged(ctx context.Context, base *Auth, auth *Auth, requireActive bool, mode updateAuthMode) (*Auth, error) {
	if auth == nil || auth.ID == "" {
		return nil, nil
	}
	isFileSnapshot := mode == updateModeReplace && auth.HasFileSnapshot()
	if isFileSnapshot {
		// Validate file snapshot freshness under the per-auth read without
		// holding m.mu across filesystem I/O.
		m.mu.RLock()
		existingSnap, okSnap := m.auths[auth.ID]
		if okSnap && existingSnap != nil {
			if !auth.FileSnapshotMatchesDisk() {
				current := existingSnap.Clone()
				m.mu.RUnlock()
				return current, nil
			}
		} else {
			m.mu.RUnlock()
			if requireActive || auth.Disabled || auth.Status == StatusDisabled {
				return nil, nil
			}
			return m.Register(ctx, auth)
		}
		m.mu.RUnlock()
	}
	m.mu.Lock()
	existing, ok := m.auths[auth.ID]
	if !ok || existing == nil {
		m.mu.Unlock()
		if requireActive || auth.Disabled || auth.Status == StatusDisabled {
			return nil, nil
		}
		return m.Register(ctx, auth)
	}
	if requireActive && (existing.Disabled || existing.Status == StatusDisabled) {
		m.mu.Unlock()
		return nil, nil
	}
	if mode == updateModeRefresh {
		// Do not let an in-flight refresh overwrite credentials committed after its snapshot.
		if base != nil && CredentialsChanged(base, existing) {
			current := existing.Clone()
			m.mu.Unlock()
			return current, nil
		}
		if merged := MergeRefreshedAuth(base, existing, auth); merged != nil {
			auth = merged
		}
	} else if mode == updateModePrepare {
		if merged := MergePreparedAuth(base, existing, auth); merged != nil {
			auth = merged
		}
	}
	if !auth.indexAssigned && auth.Index == "" {
		auth.Index = existing.Index
		auth.indexAssigned = existing.indexAssigned
	}
	auth.Success = existing.Success
	auth.Failed = existing.Failed
	auth.recentRequests = existing.recentRequests
	if !existing.Disabled && existing.Status != StatusDisabled && !auth.Disabled && auth.Status != StatusDisabled {
		if isFileSnapshot {
			// A file snapshot observed the file on disk, but runtime cooldown and
			// refresh state live only in memory; preserve them across the replace.
			auth.ModelStates = existing.ModelStates
			auth.LastRefreshedAt = existing.LastRefreshedAt
			auth.NextRefreshAfter = existing.NextRefreshAfter
			auth.RefreshFailures = existing.RefreshFailures
			if (auth.Status == "" || auth.Status == StatusActive) && existing.Status != "" {
				auth.Status = existing.Status
			}
			if auth.StatusMessage == "" {
				auth.StatusMessage = existing.StatusMessage
			}
			auth.Unavailable = existing.Unavailable
			auth.NextRetryAfter = existing.NextRetryAfter
			if auth.LastError == nil && existing.LastError != nil {
				auth.LastError = cloneError(existing.LastError)
			}
			// A refresh that confirms quota restoration (issue #6690) releases the
			// credential-wide cooldown early; otherwise the active credential
			// quota below is preserved exactly as before.
			if mode == updateModeRefresh && applyDevinQuotaRestoration(auth, existing, time.Now()) {
				auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
			} else {
				observation := mergeQuotaObservation(auth.Quota, existing.Quota)
				auth.Quota = existing.Quota.Clone()
				auth.Quota.ObservedAt = observation.ObservedAt
				auth.Quota.Signals = observation.Signals
				auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
			}
		} else if len(auth.ModelStates) == 0 && len(existing.ModelStates) > 0 {
			auth.ModelStates = existing.ModelStates
		}
		// When credentials change, stale unauthorized failures and model cooldowns
		// no longer describe the new credential, so clear them immediately.
		if CredentialsChanged(existing, auth) || mode == updateModeRefresh {
			auth.RejectedAccessToken = ""
			if hasUnauthorizedAuthFailure(existing) || (auth.LastError != nil && isUnauthorizedError(auth.LastError)) {
				auth.Unavailable = false
				auth.NextRetryAfter = time.Time{}
				auth.cooldownRecordedSeq = 0
				auth.LastError = nil
				auth.StatusMessage = ""
				auth.Status = StatusActive
			}
			if resumed := clearUnauthorizedModelStates(auth, time.Now()); len(resumed) > 0 {
				now := time.Now()
				updateAggregatedAvailability(auth, now)
				if !hasModelError(auth, now) {
					auth.LastError = nil
					auth.StatusMessage = ""
					auth.Status = StatusActive
					auth.Unavailable = false
					auth.NextRetryAfter = time.Time{}
				}
			}
		} else {
			auth.RejectedAccessToken = existing.RejectedAccessToken
		}
	}
	if isFileSnapshot && auth.CreatedAt.IsZero() {
		auth.CreatedAt = existing.CreatedAt
	}
	auth.EnsureIndex()
	if existing.Generation >= auth.Generation {
		auth.Generation = existing.Generation + 1
	}
	auth.ClearFileSnapshot()
	authClone := auth.Clone()
	m.auths[auth.ID] = authClone
	m.mu.Unlock()
	m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	if m.scheduler != nil {
		m.scheduler.upsertAuth(authClone)
	}
	m.structuralEpoch.Add(1)
	if authClone.Disabled || authClone.Status == StatusDisabled {
		m.removeRefreshSchedule(auth.ID)
	} else {
		m.queueRefreshReschedule(auth.ID)
	}
	// Persist failures stay non-fatal, but must not be silent: after a token
	// refresh the rotated credentials only exist in memory until persisted.
	if errPersist := m.persist(ctx, auth); errPersist != nil {
		log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("failed to persist updated auth %s (%s): %v", auth.Provider, auth.ID, errPersist)
	}
	m.hook.OnAuthUpdated(ctx, auth.Clone())
	return auth.Clone(), nil
}

// MergeMetadata atomically updates selected metadata fields without replacing concurrent auth state.
func (m *Manager) MergeMetadata(ctx context.Context, id string, updates map[string]any, deletes []string) (*Auth, error) {
	if m == nil || strings.TrimSpace(id) == "" {
		return nil, nil
	}
	m.mu.Lock()
	existing := m.auths[id]
	if existing == nil {
		m.mu.Unlock()
		return nil, nil
	}
	updated := existing.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	maps.Copy(updated.Metadata, updates)
	for _, key := range deletes {
		delete(updated.Metadata, key)
	}
	updated.EnsureIndex()
	updatedClone := updated.Clone()
	m.auths[id] = updatedClone
	// Snapshot before unlocking: MarkResult mutates the published auth in place.
	var mergeSchedulerSnapshot *Auth
	if m.scheduler != nil {
		mergeSchedulerSnapshot = updatedClone.Clone()
	}
	m.mu.Unlock()
	m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	if m.scheduler != nil {
		m.scheduler.upsertAuth(mergeSchedulerSnapshot)
	}
	m.queueRefreshReschedule(id)
	// Persist failures stay non-fatal, but must not be silent: the merged
	// metadata only exists in memory until persisted.
	if errPersist := m.persist(ctx, updated); errPersist != nil {
		log.WithFields(log.Fields{"auth_id": updated.ID, "credential": updated.ID, "provider": updated.Provider}).Warnf("failed to persist updated auth %s (%s): %v", updated.Provider, updated.ID, errPersist)
	}
	m.hook.OnAuthUpdated(ctx, updated.Clone())
	return updated.Clone(), nil
}

// Remove deletes an auth entry and clears its scheduler and auto-refresh state.
func (m *Manager) Remove(ctx context.Context, id string) {
	if m == nil {
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}

	m.mu.Lock()
	auth, ok := m.auths[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	delete(m.auths, id)
	m.mu.Unlock()

	// Release only the removed credential's execution sessions when the executor
	// supports per-auth cleanup; other credentials' sessions stay connected.
	if auth != nil {
		provider := strings.ToLower(strings.TrimSpace(auth.Provider))
		if exec, okExec := m.Executor(provider); okExec && exec != nil {
			if authCloser, okAuthCloser := exec.(AuthExecutionSessionCloser); okAuthCloser && authCloser != nil {
				authCloser.CloseAuthExecutionSessions(id)
			}
		}
	}

	m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	if m.scheduler != nil {
		m.scheduler.removeAuth(id)
	}
	m.structuralEpoch.Add(1)
	m.removeRefreshSchedule(id)
	m.persistLocks.Delete(id)
	if m.store != nil {
		_ = m.store.Delete(ctx, id)
	}
}

// Load resets manager state from the backing store.
func (m *Manager) Load(ctx context.Context) error {
	m.mu.Lock()
	if m.store == nil {
		m.mu.Unlock()
		return nil
	}
	items, err := m.store.List(ctx)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	m.auths = make(map[string]*Auth, len(items))
	for _, auth := range items {
		if auth == nil || auth.ID == "" {
			continue
		}
		auth.EnsureIndex()
		m.auths[auth.ID] = auth.Clone()
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	m.rebuildAPIKeyModelAliasLocked(cfg)
	m.mu.Unlock()
	m.structuralEpoch.Add(1)
	m.syncScheduler()
	return nil
}

func (m *Manager) handleExecutionError(lastErr error) error {
	if lastErr != nil {
		return lastErr
	}
	return &Error{Code: "auth_not_found", Message: "no auth available"}
}

// Execute performs a non-streaming execution using the configured selector and executor.
// It supports multiple providers for the same model and round-robins the starting provider per model.
func (m *Manager) Execute(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	scope := m.beginInFlight("")
	defer func() { scope.end() }()
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, opts.ProxyURL)
	ctx = contextWithInFlightScope(ctx, scope)
	normalized := m.normalizeProviders(providers)
	if len(normalized) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	if !opts.IsAuto {
		return m.executeWithResolvedModel(ctx, normalized, req, opts)
	}
	return m.executeAutoWithModelFailover(ctx, normalized, req, opts)
}

func (m *Manager) executeAutoWithModelFailover(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	_, maxRetryCredentials, _ := m.retrySettings()
	excluded := make(map[string]struct{})
	var lastErr error
	for attempt := 0; attempt < autoModelFailoverMaxAttempts; attempt++ {
		if ctx != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return cliproxyexecutor.Response{}, errCtx
			}
		}
		attemptProviders, attemptReq, ok := m.prepareAutoAttempt(providers, req, excluded)
		if !ok {
			break
		}
		resp, errExec := m.executeMixedOnce(ctx, attemptProviders, attemptReq, opts, maxRetryCredentials)
		if errExec == nil {
			return resp, nil
		}
		lastErr = errExec
		excludeAutoModel(excluded, attemptReq.Model)
		if isRequestInvalidError(errExec) {
			return cliproxyexecutor.Response{}, errExec
		}
		if hasAntigravityProvider(attemptProviders) && shouldAttemptAntigravityCreditsFallback(m, errExec, attemptProviders) {
			if fallback, okCredits, errCredits := m.tryAntigravityCreditsExecute(ctx, attemptReq, opts); errCredits != nil {
				return cliproxyexecutor.Response{}, errCredits
			} else if okCredits {
				return fallback, nil
			}
		}
		// Failure already disabled the model via MarkResult(IsAuto). Re-resolve on next loop.
		log.Debugf("auto model failover: model %q failed (%v), trying next model", attemptReq.Model, errExec)
	}
	if lastErr != nil {
		return cliproxyexecutor.Response{}, lastErr
	}
	return cliproxyexecutor.Response{}, &Error{Code: "auth_not_found", Message: "no auto model available"}
}

// ExecuteCount performs a non-streaming execution using the configured selector and executor.
// It supports multiple providers for the same model and round-robins the starting provider per model.
func (m *Manager) ExecuteCount(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	scope := m.beginInFlight("")
	defer func() { scope.end() }()
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, opts.ProxyURL)
	ctx = contextWithInFlightScope(ctx, scope)
	normalized := m.normalizeProviders(providers)
	if len(normalized) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	if !opts.IsAuto {
		return m.executeCountWithResolvedModel(ctx, normalized, req, opts)
	}
	return m.executeCountAutoWithModelFailover(ctx, normalized, req, opts)
}

func (m *Manager) executeCountAutoWithModelFailover(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	_, maxRetryCredentials, _ := m.retrySettings()
	excluded := make(map[string]struct{})
	var lastErr error
	for attempt := 0; attempt < autoModelFailoverMaxAttempts; attempt++ {
		if ctx != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return cliproxyexecutor.Response{}, errCtx
			}
		}
		attemptProviders, attemptReq, ok := m.prepareAutoAttempt(providers, req, excluded)
		if !ok {
			break
		}
		resp, errExec := m.executeCountMixedOnce(ctx, attemptProviders, attemptReq, opts, maxRetryCredentials)
		if errExec == nil {
			return resp, nil
		}
		lastErr = errExec
		excludeAutoModel(excluded, attemptReq.Model)
		if isRequestInvalidError(errExec) {
			return cliproxyexecutor.Response{}, errExec
		}
		log.Debugf("auto model failover (count): model %q failed (%v), trying next model", attemptReq.Model, errExec)
	}
	if lastErr != nil {
		return cliproxyexecutor.Response{}, lastErr
	}
	return cliproxyexecutor.Response{}, &Error{Code: "auth_not_found", Message: "no auto model available"}
}

// ExecuteStream performs a streaming execution using the configured selector and executor.
// It supports multiple providers for the same model and round-robins the starting provider per model.
func (m *Manager) ExecuteStream(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	// Keep the request counted as in-flight for the whole stream lifetime, not
	// just until the first chunk arrives.
	scope := m.beginInFlight("")
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, opts.ProxyURL)
	ctx = contextWithInFlightScope(ctx, scope)
	normalized := m.normalizeProviders(providers)
	if len(normalized) == 0 {
		scope.end()
		return nil, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	var result *cliproxyexecutor.StreamResult
	var err error
	if !opts.IsAuto {
		result, err = m.executeStreamWithResolvedModel(ctx, normalized, req, opts)
	} else {
		result, err = m.executeStreamAutoWithModelFailover(ctx, normalized, req, opts)
	}
	if err != nil {
		scope.end()
		return nil, err
	}
	return wrapInFlightStreamResult(result, scope, ctx), nil
}

func (m *Manager) executeStreamAutoWithModelFailover(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	_, maxRetryCredentials, _ := m.retrySettings()
	excluded := make(map[string]struct{})
	var lastErr error
	var lastHeaders http.Header
	for attempt := 0; attempt < autoModelFailoverMaxAttempts; attempt++ {
		if ctx != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return nil, errCtx
			}
		}
		attemptProviders, attemptReq, ok := m.prepareAutoAttempt(providers, req, excluded)
		if !ok {
			break
		}
		result, err := m.executeStreamMixedOnce(ctx, attemptProviders, attemptReq, opts, maxRetryCredentials)
		if err != nil {
			lastErr = err
			excludeAutoModel(excluded, attemptReq.Model)
			if isRequestInvalidError(err) {
				return nil, err
			}
			if hasAntigravityProvider(attemptProviders) && shouldAttemptAntigravityCreditsFallback(m, err, attemptProviders) {
				if fallback, okCredits, errCredits := m.tryAntigravityCreditsExecuteStream(ctx, attemptReq, opts); errCredits != nil {
					return nil, errCredits
				} else if okCredits {
					return fallback, nil
				}
			}
			log.Debugf("auto model failover (stream): model %q failed (%v), trying next model", attemptReq.Model, err)
			continue
		}
		if result == nil {
			return nil, nil
		}
		buffered, closed, bootstrapErr := readStreamBootstrap(ctx, result.Chunks)
		if bootstrapErr != nil {
			lastErr = bootstrapErr
			lastHeaders = result.Headers
			excludeAutoModel(excluded, attemptReq.Model)
			if isRequestInvalidError(bootstrapErr) {
				return streamErrorResult(result.Headers, bootstrapErr), nil
			}
			if hasAntigravityProvider(attemptProviders) && shouldAttemptAntigravityCreditsFallback(m, bootstrapErr, attemptProviders) {
				if fallback, okCredits, errCredits := m.tryAntigravityCreditsExecuteStream(ctx, attemptReq, opts); errCredits != nil {
					return nil, errCredits
				} else if okCredits {
					return fallback, nil
				}
			}
			// Bootstrap failures after a returned stream are rare (pool already bootstraps).
			// excluded set is enough for same-request re-resolve; MarkResult already ran in pool on failure.
			log.Debugf("auto model failover (stream bootstrap): model %q failed (%v), trying next model", attemptReq.Model, bootstrapErr)
			continue
		}
		return replayBufferedStreamResult(result.Headers, buffered, result.Chunks, closed), nil
	}
	if lastErr != nil {
		if lastHeaders != nil {
			return streamErrorResult(lastHeaders, lastErr), nil
		}
		return nil, lastErr
	}
	return nil, &Error{Code: "auth_not_found", Message: "no auto model available"}
}

// prepareAutoAttempt re-resolves the global auto model and its providers for one attempt.
// Returns ok=false when no candidate remains.
func (m *Manager) prepareAutoAttempt(providers []string, req cliproxyexecutor.Request, excluded map[string]struct{}) ([]string, cliproxyexecutor.Request, bool) {
	// Keep any thinking suffix from the current request model.
	suffix := thinking.ParseSuffix(req.Model)
	resolvedBase := util.ResolveAutoModelExcluding(excluded)
	if strings.TrimSpace(resolvedBase) == "" {
		return nil, req, false
	}
	nextModel := preserveResolvedModelSuffix(resolvedBase, suffix)
	nextReq := req
	nextReq.Model = nextModel

	// Recompute providers from the newly resolved model so failover can leave the first provider.
	nextProviders := util.GetProviderName(thinking.ParseSuffix(nextModel).ModelName)
	if len(nextProviders) == 0 {
		// Fall back to original provider list when registry lookup is empty.
		nextProviders = providers
	}
	nextProviders = m.normalizeProviders(nextProviders)
	if len(nextProviders) == 0 {
		return nil, req, false
	}
	return nextProviders, nextReq, true
}

func excludeAutoModel(excluded map[string]struct{}, model string) {
	if excluded == nil {
		return
	}
	base := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if base == "" {
		base = strings.TrimSpace(model)
	}
	if base != "" {
		excluded[base] = struct{}{}
	}
}

func replayBufferedStreamResult(headers http.Header, buffered []cliproxyexecutor.StreamChunk, remaining <-chan cliproxyexecutor.StreamChunk, closed bool) *cliproxyexecutor.StreamResult {
	out := make(chan cliproxyexecutor.StreamChunk, 16)
	go func() {
		defer close(out)
		for _, chunk := range buffered {
			out <- chunk
		}
		if closed {
			return
		}
		for chunk := range remaining {
			out <- chunk
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: cloneHTTPHeader(headers), Chunks: out}
}

func (m *Manager) executeWithResolvedModel(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	_, maxRetryCredentials, maxWait := m.retrySettings()

	var lastErr error
	for attempt := 0; ; attempt++ {
		resp, errExec := m.executeMixedOnce(ctx, providers, req, opts, maxRetryCredentials)
		if errExec == nil {
			return resp, nil
		}
		lastErr = errExec
		wait, shouldRetry := m.shouldRetryAfterError(errExec, attempt, providers, req.Model, maxWait)
		if !shouldRetry {
			break
		}
		if errWait := waitForCooldown(ctx, wait); errWait != nil {
			return cliproxyexecutor.Response{}, errWait
		}
	}
	if lastErr != nil {
		if hasAntigravityProvider(providers) && shouldAttemptAntigravityCreditsFallback(m, lastErr, providers) {
			if fallback, ok, errCredits := m.tryAntigravityCreditsExecute(ctx, req, opts); errCredits != nil {
				return cliproxyexecutor.Response{}, errCredits
			} else if ok {
				return fallback, nil
			}
		}
		return cliproxyexecutor.Response{}, lastErr
	}
	return cliproxyexecutor.Response{}, &Error{Code: "auth_not_found", Message: "no auth available"}
}

// ExecuteCount performs a non-streaming execution using the configured selector and executor.
// It supports multiple providers for the same model and round-robins the starting provider per model.
func (m *Manager) executeCountWithResolvedModel(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	normalized := m.normalizeProviders(providers)
	if len(normalized) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}

	_, maxRetryCredentials, maxWait := m.retrySettings()

	var lastErr error
	for attempt := 0; ; attempt++ {
		resp, errExec := m.executeCountMixedOnce(ctx, providers, req, opts, maxRetryCredentials)
		if errExec == nil {
			return resp, nil
		}
		lastErr = errExec
		wait, shouldRetry := m.shouldRetryAfterError(errExec, attempt, providers, req.Model, maxWait)
		if !shouldRetry {
			break
		}
		if errWait := waitForCooldown(ctx, wait); errWait != nil {
			return cliproxyexecutor.Response{}, errWait
		}
	}
	return cliproxyexecutor.Response{}, m.handleExecutionError(lastErr)
}

func (m *Manager) executeStreamWithResolvedModel(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	_, maxRetryCredentials, maxWait := m.retrySettings()

	var lastErr error
	for attempt := 0; ; attempt++ {
		result, errStream := m.executeStreamMixedOnce(ctx, providers, req, opts, maxRetryCredentials)
		if errStream == nil {
			if result == nil {
				return nil, nil
			}
			buffered, closed, bootstrapErr := readStreamBootstrap(ctx, result.Chunks)
			if bootstrapErr == nil {
				return replayBufferedStreamResult(result.Headers, buffered, result.Chunks, closed), nil
			}
			lastErr = bootstrapErr
			if hasAntigravityProvider(providers) && shouldAttemptAntigravityCreditsFallback(m, bootstrapErr, providers) {
				if fallback, ok, errCredits := m.tryAntigravityCreditsExecuteStream(ctx, req, opts); errCredits != nil {
					return nil, errCredits
				} else if ok {
					return fallback, nil
				}
			}
			wait, shouldRetry := m.shouldRetryAfterError(bootstrapErr, attempt, providers, req.Model, maxWait)
			if !shouldRetry {
				return streamErrorResult(result.Headers, bootstrapErr), nil
			}
			if errWait := waitForCooldown(ctx, wait); errWait != nil {
				return nil, errWait
			}
			continue
		}
		lastErr = errStream
		if hasAntigravityProvider(providers) && shouldAttemptAntigravityCreditsFallback(m, errStream, providers) {
			if fallback, ok, errCredits := m.tryAntigravityCreditsExecuteStream(ctx, req, opts); errCredits != nil {
				return nil, errCredits
			} else if ok {
				return fallback, nil
			}
		}
		wait, shouldRetry := m.shouldRetryAfterError(errStream, attempt, providers, req.Model, maxWait)
		if !shouldRetry {
			break
		}
		if errWait := waitForCooldown(ctx, wait); errWait != nil {
			return nil, errWait
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
}

func (m *Manager) prepareRequestAuth(ctx context.Context, auth *Auth, executor ProviderExecutor) (*Auth, error) {
	if auth == nil || executor == nil {
		return auth, nil
	}
	preparer, ok := executor.(RequestAuthPreparer)
	if !ok || preparer == nil || !preparer.ShouldPrepareRequestAuth(auth) {
		return auth, nil
	}
	base := auth.Clone()
	updated, err := preparer.PrepareRequestAuth(ctx, base.Clone())
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return auth, nil
	}
	persistCtx := ctx
	if shouldSkipPersist(ctx) {
		persistCtx = context.Background()
	}
	saved, errUpdate := m.UpdatePreparedAuth(persistCtx, base, updated)
	if errUpdate != nil {
		return nil, errUpdate
	}
	if saved != nil {
		return saved, nil
	}
	return auth, nil
}

func (m *Manager) executeMixedOnce(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, maxRetryCredentials int) (cliproxyexecutor.Response, error) {
	if len(providers) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	routeModel := req.Model
	opts = ensureRequestedModelMetadata(opts, routeModel)
	homeMode := m.HomeEnabled()
	homeAuthCount := 1
	tried := make(map[string]struct{})
	providerAttempts := m.newProviderAttemptCounter()
	attempted := make(map[string]struct{})
	var lastErr error
	for {
		if !homeMode && maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials {
			if lastErr != nil {
				return cliproxyexecutor.Response{}, lastErr
			}
			return cliproxyexecutor.Response{}, &Error{Code: "auth_not_found", Message: "no auth available"}
		}
		pickOpts := opts
		if homeMode {
			pickOpts = withHomeAuthCount(opts, homeAuthCount)
		}
		auth, executor, provider, errPick := m.pickNextMixed(ctx, providers, routeModel, pickOpts, tried)
		if errPick != nil {
			if shouldReturnLastErrorOnPickFailure(homeMode, lastErr, errPick) {
				return cliproxyexecutor.Response{}, lastErr
			}
			return cliproxyexecutor.Response{}, errPick
		}

		// Update the in-flight scope with the actual provider now that auth has been selected.
		updateInFlightScopeProvider(ctx, provider)

		entry := logEntryWithRequestID(ctx)
		debugLogAuthSelection(entry, auth, provider, req.Model)
		publishSelectedAuthMetadata(opts.Metadata, auth)

		preparedAuth, errPrepare := m.prepareRequestAuth(ctx, auth, executor)
		if errPrepare != nil {
			return cliproxyexecutor.Response{}, errPrepare
		}
		auth = preparedAuth

		tried[auth.ID] = struct{}{}
		if providerAttempts.record(auth) {
			// The group reached its per-request cap: exclude its remaining
			// credentials so a lower-priority provider is reached instead of
			// burning the whole global allowance on one group.
			m.excludeProviderGroupFromTried(providerAttempts, auth, tried)
		}
		execCtx := ctx
		if rt := m.roundTripperFor(auth); rt != nil {
			execCtx = context.WithValue(execCtx, roundTripperContextKey{}, rt)
		}
		execCtx = contextWithRequestedModelAlias(execCtx, opts, routeModel)
		execCtx = newUpstreamAttemptContext(execCtx)

		models, pooled := m.preparedExecutionModelsForRequest(auth, routeModel, opts.IsAuto)
		if len(models) == 0 {
			continue
		}
		attempted[auth.ID] = struct{}{}
		var authErr error
		for _, upstreamModel := range models {
			execCtx = newUpstreamAttemptContext(execCtx)
			resultModel := m.stateModelForExecution(auth, routeModel, upstreamModel, pooled)
			execReq := req
			execReq.Model = upstreamModel
			executionSeq := m.nextExecutionSeq()
			resp, errExec := executor.Execute(execCtx, auth, execReq, opts)
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, Success: errExec == nil, IsAuto: opts.IsAuto, ExecutionSeq: executionSeq}
			if errExec != nil {
				if errCtx := execCtx.Err(); errCtx != nil {
					return cliproxyexecutor.Response{}, errCtx
				}
				result.Error = newErrorFromExecution(errExec)
				if ra := retryAfterFromError(errExec); ra != nil {
					result.RetryAfter = ra
				}
				if isCredentialScopedError(errExec) {
					result.CredentialScope = true
				}
				m.MarkResult(execCtx, result)
				if isRequestInvalidError(errExec) {
					return cliproxyexecutor.Response{}, errExec
				}
				authErr = errExec
				if result.CredentialScope {
					break
				}
				continue
			}
			m.MarkResult(execCtx, result)
			return resp, nil
		}
		if authErr != nil {
			if isRequestInvalidError(authErr) {
				return cliproxyexecutor.Response{}, authErr
			}
			lastErr = authErr
			if homeMode {
				homeAuthCount++
			}
			continue
		}
	}
}

func (m *Manager) executeCountMixedOnce(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, maxRetryCredentials int) (cliproxyexecutor.Response, error) {
	if len(providers) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	routeModel := req.Model
	opts = ensureRequestedModelMetadata(opts, routeModel)
	homeMode := m.HomeEnabled()
	homeAuthCount := 1
	tried := make(map[string]struct{})
	providerAttempts := m.newProviderAttemptCounter()
	attempted := make(map[string]struct{})
	var lastErr error
	for {
		if !homeMode && maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials {
			if lastErr != nil {
				return cliproxyexecutor.Response{}, lastErr
			}
			return cliproxyexecutor.Response{}, &Error{Code: "auth_not_found", Message: "no auth available"}
		}
		pickOpts := opts
		if homeMode {
			pickOpts = withHomeAuthCount(opts, homeAuthCount)
		}
		auth, executor, provider, errPick := m.pickNextMixed(ctx, providers, routeModel, pickOpts, tried)
		if errPick != nil {
			if shouldReturnLastErrorOnPickFailure(homeMode, lastErr, errPick) {
				return cliproxyexecutor.Response{}, lastErr
			}
			return cliproxyexecutor.Response{}, errPick
		}

		// Update the in-flight scope with the actual provider now that auth has been selected.
		updateInFlightScopeProvider(ctx, provider)

		entry := logEntryWithRequestID(ctx)
		debugLogAuthSelection(entry, auth, provider, req.Model)
		publishSelectedAuthMetadata(opts.Metadata, auth)

		preparedAuth, errPrepare := m.prepareRequestAuth(ctx, auth, executor)
		if errPrepare != nil {
			return cliproxyexecutor.Response{}, errPrepare
		}
		auth = preparedAuth

		tried[auth.ID] = struct{}{}
		if providerAttempts.record(auth) {
			// The group reached its per-request cap: exclude its remaining
			// credentials so a lower-priority provider is reached instead of
			// burning the whole global allowance on one group.
			m.excludeProviderGroupFromTried(providerAttempts, auth, tried)
		}
		execCtx := ctx
		if rt := m.roundTripperFor(auth); rt != nil {
			execCtx = context.WithValue(execCtx, roundTripperContextKey{}, rt)
		}
		execCtx = contextWithRequestedModelAlias(execCtx, opts, routeModel)
		execCtx = newUpstreamAttemptContext(execCtx)

		models, pooled := m.preparedExecutionModelsForRequest(auth, routeModel, opts.IsAuto)
		if len(models) == 0 {
			continue
		}
		attempted[auth.ID] = struct{}{}
		var authErr error
		for _, upstreamModel := range models {
			execCtx = newUpstreamAttemptContext(execCtx)
			resultModel := m.stateModelForExecution(auth, routeModel, upstreamModel, pooled)
			execReq := req
			execReq.Model = upstreamModel
			countExecutionSeq := m.nextExecutionSeq()
			resp, errExec := executor.CountTokens(execCtx, auth, execReq, opts)
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, Success: errExec == nil, IsAuto: opts.IsAuto, SkipQuotaObservation: true, ExecutionSeq: countExecutionSeq}
			if errExec != nil {
				if errCtx := execCtx.Err(); errCtx != nil {
					return cliproxyexecutor.Response{}, errCtx
				}
				// An upstream without a count_tokens endpoint must not lose
				// availability, so the attempt is recorded without penalizing
				// the credential.
				if isCountTokensEndpointNotFoundError(errExec, req.Model) {
					authErr = errExec
					continue
				}
				result.Error = newErrorFromExecution(errExec)
				if ra := retryAfterFromError(errExec); ra != nil {
					result.RetryAfter = ra
				}
				if isCredentialScopedError(errExec) {
					result.CredentialScope = true
				}
				m.MarkResult(execCtx, result)
				if isRequestInvalidError(errExec) {
					return cliproxyexecutor.Response{}, errExec
				}
				authErr = errExec
				if result.CredentialScope {
					break
				}
				continue
			}
			m.MarkResult(execCtx, result)
			return resp, nil
		}
		if authErr != nil {
			if isRequestInvalidError(authErr) {
				return cliproxyexecutor.Response{}, authErr
			}
			lastErr = authErr
			if homeMode {
				homeAuthCount++
			}
			continue
		}
	}
}

func (m *Manager) executeStreamMixedOnce(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, maxRetryCredentials int) (*cliproxyexecutor.StreamResult, error) {
	if len(providers) == 0 {
		return nil, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	routeModel := req.Model
	opts = ensureRequestedModelMetadata(opts, routeModel)
	homeMode := m.HomeEnabled()
	homeAuthCount := 1
	tried := make(map[string]struct{})
	providerAttempts := m.newProviderAttemptCounter()
	attempted := make(map[string]struct{})
	var lastErr error
	for {
		if !homeMode && maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials {
			if lastErr != nil {
				var bootstrapErr *streamBootstrapError
				if errors.As(lastErr, &bootstrapErr) && bootstrapErr != nil {
					return streamErrorResult(bootstrapErr.Headers(), bootstrapErr.cause), nil
				}
				return nil, lastErr
			}
			return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
		}
		pickOpts := opts
		if homeMode {
			pickOpts = withHomeAuthCount(opts, homeAuthCount)
		}
		auth, executor, provider, errPick := m.pickNextMixed(ctx, providers, routeModel, pickOpts, tried)
		if errPick != nil {
			if lastErr != nil {
				var bootstrapErr *streamBootstrapError
				if errors.As(lastErr, &bootstrapErr) && bootstrapErr != nil {
					return streamErrorResult(bootstrapErr.Headers(), bootstrapErr.cause), nil
				}
				return nil, lastErr
			}
			return nil, errPick
		}

		// Update the in-flight scope with the actual provider now that auth has been selected.
		updateInFlightScopeProvider(ctx, provider)

		entry := logEntryWithRequestID(ctx)
		debugLogAuthSelection(entry, auth, provider, req.Model)
		publishSelectedAuthMetadata(opts.Metadata, auth)

		preparedAuth, errPrepare := m.prepareRequestAuth(ctx, auth, executor)
		if errPrepare != nil {
			return nil, errPrepare
		}
		auth = preparedAuth

		tried[auth.ID] = struct{}{}
		if providerAttempts.record(auth) {
			// The group reached its per-request cap: exclude its remaining
			// credentials so a lower-priority provider is reached instead of
			// burning the whole global allowance on one group.
			m.excludeProviderGroupFromTried(providerAttempts, auth, tried)
		}
		execCtx := ctx
		if rt := m.roundTripperFor(auth); rt != nil {
			execCtx = context.WithValue(execCtx, roundTripperContextKey{}, rt)
		}
		// Enrich before auth preparation so prepare-stage usage records observe the client request.
		execCtx = contextWithRequestedModelAlias(execCtx, opts, routeModel)
		execCtx = newUpstreamAttemptContext(execCtx)
		models, pooled := m.preparedExecutionModelsForRequest(auth, routeModel, opts.IsAuto)
		if len(models) == 0 {
			continue
		}
		attempted[auth.ID] = struct{}{}
		streamResult, errStream := m.executeStreamWithModelPool(execCtx, executor, auth, provider, req, opts, routeModel, models, pooled)
		if errStream != nil {
			if errCtx := execCtx.Err(); errCtx != nil {
				return nil, errCtx
			}
			if isRequestInvalidError(errStream) || cliproxyexecutor.IsUpstreamWebsocketTurnError(errStream) {
				return nil, errStream
			}
			lastErr = errStream
			if homeMode {
				homeAuthCount++
			}
			continue
		}
		return streamResult, nil
	}
}

func ensureRequestedModelMetadata(opts cliproxyexecutor.Options, requestedModel string) cliproxyexecutor.Options {
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return opts
	}
	if hasRequestedModelMetadata(opts.Metadata) {
		return opts
	}
	if len(opts.Metadata) == 0 {
		opts.Metadata = map[string]any{cliproxyexecutor.RequestedModelMetadataKey: requestedModel}
		return opts
	}
	meta := make(map[string]any, len(opts.Metadata)+1)
	maps.Copy(meta, opts.Metadata)
	meta[cliproxyexecutor.RequestedModelMetadataKey] = requestedModel
	opts.Metadata = meta
	return opts
}

func withHomeAuthCount(opts cliproxyexecutor.Options, count int) cliproxyexecutor.Options {
	if count <= 0 {
		count = 1
	}
	meta := make(map[string]any, len(opts.Metadata)+1)
	for k, v := range opts.Metadata {
		meta[k] = v
	}
	meta[homeAuthCountMetadataKey] = count
	opts.Metadata = meta
	return opts
}

func homeAuthCountFromMetadata(meta map[string]any) int {
	if len(meta) == 0 {
		return 1
	}
	switch value := meta[homeAuthCountMetadataKey].(type) {
	case int:
		if value > 0 {
			return value
		}
	case int64:
		if value > 0 {
			return int(value)
		}
	case float64:
		if value > 0 {
			return int(value)
		}
	}
	return 1
}

func hasRequestedModelMetadata(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	raw, ok := meta[cliproxyexecutor.RequestedModelMetadataKey]
	if !ok || raw == nil {
		return false
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case []byte:
		return strings.TrimSpace(string(v)) != ""
	default:
		return false
	}
}

func contextWithRequestedModelAlias(ctx context.Context, opts cliproxyexecutor.Options, fallback string) context.Context {
	alias := requestedModelAliasFromOptions(opts, fallback)
	ctx = coreusage.WithRequestedModelAlias(ctx, alias)
	if len(opts.Metadata) == 0 {
		return ctx
	}
	if raw, ok := opts.Metadata[cliproxyexecutor.ReasoningEffortMetadataKey]; ok {
		switch value := raw.(type) {
		case string:
			ctx = coreusage.WithReasoningEffort(ctx, value)
		case []byte:
			ctx = coreusage.WithReasoningEffort(ctx, string(value))
		}
	}
	if raw, ok := opts.Metadata[cliproxyexecutor.ServiceTierMetadataKey]; ok {
		switch value := raw.(type) {
		case string:
			ctx = coreusage.WithServiceTier(ctx, value)
		case []byte:
			ctx = coreusage.WithServiceTier(ctx, string(value))
		}
	}
	return ctx
}

func requestedModelAliasFromOptions(opts cliproxyexecutor.Options, fallback string) string {
	fallback = strings.TrimSpace(fallback)
	if len(opts.Metadata) == 0 {
		return fallback
	}
	raw, ok := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey]
	if !ok || raw == nil {
		return fallback
	}
	switch value := raw.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return fallback
		}
		return strings.TrimSpace(value)
	case []byte:
		if len(value) == 0 {
			return fallback
		}
		return strings.TrimSpace(string(value))
	default:
		return fallback
	}
}

func pinnedAuthIDFromMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	raw, ok := meta[cliproxyexecutor.PinnedAuthMetadataKey]
	if !ok || raw == nil {
		return ""
	}
	switch val := raw.(type) {
	case string:
		return strings.TrimSpace(val)
	case []byte:
		return strings.TrimSpace(string(val))
	default:
		return ""
	}
}

func disallowFreeAuthFromMetadata(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	raw, ok := meta[cliproxyexecutor.DisallowFreeAuthMetadataKey]
	if !ok || raw == nil {
		return false
	}
	switch val := raw.(type) {
	case bool:
		return val
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(val))
		return err == nil && parsed
	case []byte:
		parsed, err := strconv.ParseBool(strings.TrimSpace(string(val)))
		return err == nil && parsed
	default:
		return false
	}
}

func isFreeCodexAuth(auth *Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["plan_type"]), "free")
}

func publishSelectedAuthMetadata(meta map[string]any, auth *Auth) {
	if len(meta) == 0 || auth == nil {
		return
	}
	if authID := strings.TrimSpace(auth.ID); authID != "" {
		meta[cliproxyexecutor.SelectedAuthMetadataKey] = authID
		if callback, ok := meta[cliproxyexecutor.SelectedAuthCallbackMetadataKey].(func(string)); ok && callback != nil {
			callback(authID)
		}
	}
	if authIndex := strings.TrimSpace(auth.EnsureIndex()); authIndex != "" {
		meta[cliproxyexecutor.SelectedAuthIndexMetadataKey] = authIndex
		if callback, ok := meta[cliproxyexecutor.SelectedAuthIndexCallbackMetadataKey].(func(string)); ok && callback != nil {
			callback(authIndex)
		}
	}
}

func rewriteModelForAuth(model string, auth *Auth) string {
	if auth == nil || model == "" {
		return model
	}
	prefix := strings.TrimSpace(auth.Prefix)
	if prefix == "" {
		return model
	}
	needle := prefix + "/"
	if !strings.HasPrefix(model, needle) {
		return model
	}
	return strings.TrimPrefix(model, needle)
}

func (m *Manager) applyAPIKeyModelAlias(auth *Auth, requestedModel string) string {
	if m == nil || auth == nil {
		return requestedModel
	}

	kind, _ := auth.AccountInfo()
	if !strings.EqualFold(strings.TrimSpace(kind), "api_key") {
		return requestedModel
	}

	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return requestedModel
	}

	// Fast path: lookup per-auth mapping table (keyed by auth.ID).
	if resolved := m.lookupAPIKeyUpstreamModel(auth.ID, requestedModel); resolved != "" {
		return resolved
	}

	// Slow path: scan config for the matching credential entry and resolve alias.
	// This acts as a safety net if mappings are stale or auth.ID is missing.
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}

	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	upstreamModel := ""
	switch provider {
	case "gemini":
		upstreamModel = resolveUpstreamModelForGeminiAPIKey(cfg, auth, requestedModel)
	case "claude":
		upstreamModel = resolveUpstreamModelForClaudeAPIKey(cfg, auth, requestedModel)
	case "codex":
		upstreamModel = resolveUpstreamModelForCodexAPIKey(cfg, auth, requestedModel)
	case "vertex":
		upstreamModel = resolveUpstreamModelForVertexAPIKey(cfg, auth, requestedModel)
	default:
		upstreamModel = resolveUpstreamModelForOpenAICompatAPIKey(cfg, auth, requestedModel)
	}

	// Return upstream model if found, otherwise return requested model.
	if upstreamModel != "" {
		return upstreamModel
	}
	return requestedModel
}

// APIKeyConfigEntry is a generic interface for API key configurations.
type APIKeyConfigEntry interface {
	GetAPIKey() string
	GetBaseURL() string
}

func resolveAPIKeyConfig[T APIKeyConfigEntry](entries []T, auth *Auth) *T {
	if auth == nil || len(entries) == 0 {
		return nil
	}
	attrKey, attrBase := "", ""
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range entries {
		entry := &entries[i]
		cfgKey := strings.TrimSpace((*entry).GetAPIKey())
		cfgBase := strings.TrimSpace((*entry).GetBaseURL())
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
		for i := range entries {
			entry := &entries[i]
			if strings.EqualFold(strings.TrimSpace((*entry).GetAPIKey()), attrKey) {
				return entry
			}
		}
	}
	return nil
}

func resolveGeminiAPIKeyConfig(cfg *internalconfig.Config, auth *Auth) *internalconfig.GeminiKey {
	if cfg == nil {
		return nil
	}
	return resolveAPIKeyConfig(cfg.GeminiKey, auth)
}

func resolveClaudeAPIKeyConfig(cfg *internalconfig.Config, auth *Auth) *internalconfig.ClaudeKey {
	if cfg == nil {
		return nil
	}
	return resolveAPIKeyConfig(cfg.ClaudeKey, auth)
}

func resolveCodexAPIKeyConfig(cfg *internalconfig.Config, auth *Auth) *internalconfig.CodexKey {
	if cfg == nil {
		return nil
	}
	return resolveAPIKeyConfig(cfg.CodexKey, auth)
}

func resolveVertexAPIKeyConfig(cfg *internalconfig.Config, auth *Auth) *internalconfig.VertexCompatKey {
	if cfg == nil {
		return nil
	}
	return resolveAPIKeyConfig(cfg.VertexCompatAPIKey, auth)
}

func resolveUpstreamModelForGeminiAPIKey(cfg *internalconfig.Config, auth *Auth, requestedModel string) string {
	entry := resolveGeminiAPIKeyConfig(cfg, auth)
	if entry == nil {
		return ""
	}
	return resolveModelAliasFromConfigModels(requestedModel, asModelAliasEntries(entry.Models))
}

func resolveUpstreamModelForClaudeAPIKey(cfg *internalconfig.Config, auth *Auth, requestedModel string) string {
	entry := resolveClaudeAPIKeyConfig(cfg, auth)
	if entry == nil {
		return ""
	}
	return resolveModelAliasFromConfigModels(requestedModel, asModelAliasEntries(entry.Models))
}

func resolveUpstreamModelForCodexAPIKey(cfg *internalconfig.Config, auth *Auth, requestedModel string) string {
	entry := resolveCodexAPIKeyConfig(cfg, auth)
	if entry == nil {
		return ""
	}
	return resolveModelAliasFromConfigModels(requestedModel, asModelAliasEntries(entry.Models))
}

func resolveUpstreamModelForVertexAPIKey(cfg *internalconfig.Config, auth *Auth, requestedModel string) string {
	entry := resolveVertexAPIKeyConfig(cfg, auth)
	if entry == nil {
		return ""
	}
	return resolveModelAliasFromConfigModels(requestedModel, asModelAliasEntries(entry.Models))
}

func resolveUpstreamModelForOpenAICompatAPIKey(cfg *internalconfig.Config, auth *Auth, requestedModel string) string {
	providerKey := ""
	compatName := ""
	if auth != nil && len(auth.Attributes) > 0 {
		providerKey = strings.TrimSpace(auth.Attributes["provider_key"])
		compatName = strings.TrimSpace(auth.Attributes["compat_name"])
	}
	if compatName == "" && !strings.EqualFold(strings.TrimSpace(auth.Provider), "openai-compatibility") {
		return ""
	}
	entry := resolveOpenAICompatConfig(cfg, providerKey, compatName, auth.Provider)
	if entry == nil {
		return ""
	}
	return resolveModelAliasFromConfigModels(requestedModel, asModelAliasEntries(entry.Models))
}

type apiKeyModelAliasTable map[string]map[string]string

func resolveOpenAICompatConfig(cfg *internalconfig.Config, providerKey, compatName, authProvider string) *internalconfig.OpenAICompatibility {
	if cfg == nil {
		return nil
	}
	candidates := make([]string, 0, 3)
	if v := strings.TrimSpace(compatName); v != "" {
		candidates = append(candidates, v)
	}
	if v := strings.TrimSpace(providerKey); v != "" {
		candidates = append(candidates, v)
	}
	if v := strings.TrimSpace(authProvider); v != "" {
		candidates = append(candidates, v)
	}
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		for _, candidate := range candidates {
			if candidate != "" && strings.EqualFold(strings.TrimSpace(candidate), compat.Name) {
				return compat
			}
		}
	}
	return nil
}

func asModelAliasEntries[T interface {
	GetName() string
	GetAlias() string
}](models []T) []modelAliasEntry {
	if len(models) == 0 {
		return nil
	}
	out := make([]modelAliasEntry, 0, len(models))
	for i := range models {
		out = append(out, models[i])
	}
	return out
}
