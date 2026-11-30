package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/clienterror"
	internallogging "github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

func (m *Manager) normalizeProviders(providers []string) []string {
	if len(providers) == 0 {
		return nil
	}
	result := make([]string, 0, len(providers))
	seen := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		p := strings.TrimSpace(strings.ToLower(provider))
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		result = append(result, p)
	}
	return result
}

func (m *Manager) retrySettings() (int, int, time.Duration) {
	if m == nil {
		return 0, 0, 0
	}
	return int(m.requestRetry.Load()), int(m.maxRetryCredentials.Load()), time.Duration(m.maxRetryInterval.Load())
}

func (m *Manager) closestCooldownWait(providers []string, model string, attempt int) (time.Duration, bool) {
	if m == nil || len(providers) == 0 {
		return 0, false
	}
	now := time.Now()
	defaultRetry := max(int(m.requestRetry.Load()), 0)
	providerSet := make(map[string]struct{}, len(providers))
	for i := range providers {
		key := strings.TrimSpace(strings.ToLower(providers[i]))
		if key == "" {
			continue
		}
		providerSet[key] = struct{}{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var (
		found   bool
		minWait time.Duration
	)
	for _, auth := range m.auths {
		if auth == nil {
			continue
		}
		providerKey := strings.TrimSpace(strings.ToLower(auth.Provider))
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		effectiveRetry := defaultRetry
		if override, ok := auth.RequestRetryOverride(); ok {
			effectiveRetry = override
		}
		if effectiveRetry < 0 {
			effectiveRetry = 0
		}
		if attempt >= effectiveRetry {
			continue
		}
		checkModel := model
		if strings.TrimSpace(model) != "" {
			checkModel = m.selectionModelForAuth(auth, model)
		}
		blocked, reason, next := isAuthBlockedForModel(auth, checkModel, now)
		if !blocked || next.IsZero() || reason == blockReasonDisabled {
			continue
		}
		wait := next.Sub(now)
		if wait < 0 {
			continue
		}
		if !found || wait < minWait {
			minWait = wait
			found = true
		}
	}
	return minWait, found
}

func (m *Manager) retryAllowed(attempt int, providers []string) bool {
	if m == nil || attempt < 0 || len(providers) == 0 {
		return false
	}
	defaultRetry := max(int(m.requestRetry.Load()), 0)
	providerSet := make(map[string]struct{}, len(providers))
	for i := range providers {
		key := strings.TrimSpace(strings.ToLower(providers[i]))
		if key == "" {
			continue
		}
		providerSet[key] = struct{}{}
	}
	if len(providerSet) == 0 {
		return false
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil {
			continue
		}
		providerKey := strings.TrimSpace(strings.ToLower(auth.Provider))
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		effectiveRetry := defaultRetry
		if override, ok := auth.RequestRetryOverride(); ok {
			effectiveRetry = override
		}
		if effectiveRetry < 0 {
			effectiveRetry = 0
		}
		if attempt < effectiveRetry {
			return true
		}
	}
	return false
}

func (m *Manager) shouldRetryAfterError(err error, attempt int, providers []string, model string, maxWait time.Duration) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	if maxWait <= 0 {
		return 0, false
	}
	status := statusCodeFromError(err)
	if status == http.StatusOK {
		return 0, false
	}
	if isRequestInvalidError(err) {
		return 0, false
	}
	if isTransientTransportError(err) {
		// Pre-HTTP dial/TLS/DNS failures retry immediately under the
		// request-retry allowance without waiting on or applying cooldowns.
		if !m.retryAllowed(attempt, providers) {
			return 0, false
		}
		return 0, true
	}
	wait, found := m.closestCooldownWait(providers, model, attempt)
	if found {
		if wait > maxWait {
			return 0, false
		}
		return wait, true
	}
	if status != http.StatusTooManyRequests {
		return 0, false
	}
	if !m.retryAllowed(attempt, providers) {
		return 0, false
	}
	retryAfter := retryAfterFromError(err)
	if retryAfter == nil || *retryAfter <= 0 || *retryAfter > maxWait {
		return 0, false
	}
	return *retryAfter, true
}

// isTransientTransportError reports pre-HTTP dial/TLS/DNS/reset failures that
// should retry under request-retry without cooling the selected credential.
func isTransientTransportError(err error) bool {
	if err == nil {
		return false
	}
	// An internal TLS establishment deadline is a transient transport failure,
	// not a caller-owned context lifecycle event.
	if cliproxyexecutor.IsConfiguredTLSHandshakeTimeoutError(err) {
		return true
	}
	// HTTP-status failures stay on the credential/status retry path.
	if statusCodeFromError(err) != 0 {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr != nil && (dnsErr.IsTimeout || dnsErr.IsTemporary || dnsErr.Timeout()) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr != nil && netErr.Timeout() {
		return true
	}
	if isTransientSyscallError(err) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr != nil {
		return true
	}
	return isTransientTransportMessage(err.Error())
}

func isTransientSyscallError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED,
		syscall.ETIMEDOUT, syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.EPIPE:
		return true
	default:
		return false
	}
}

func isTransientTransportMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	switch {
	case strings.Contains(lower, "tls: tls handshake"),
		strings.Contains(lower, "tls handshake timeout"),
		strings.Contains(lower, "wsarecv"),
		strings.Contains(lower, "wsasend"),
		strings.Contains(lower, "a connection attempt failed"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "connection reset"),
		strings.Contains(lower, "i/o timeout"),
		strings.Contains(lower, "no such host"),
		strings.Contains(lower, "server misbehaving"),
		strings.Contains(lower, "network is unreachable"),
		strings.Contains(lower, "no route to host"),
		strings.Contains(lower, "broken pipe"),
		strings.Contains(lower, "connection aborted"),
		strings.Contains(lower, "use of closed network connection"),
		strings.Contains(lower, "unexpected eof"),
		isHTTP2ClosedConnectionMessage(lower):
		return true
	default:
		return false
	}
}

// isHTTP2ClosedConnectionMessage reports HTTP/2 client connection shutdowns.
// x/net/http2 keeps these errors unexported; allow common wrappers such as url.Error.
func isHTTP2ClosedConnectionMessage(lower string) bool {
	return strings.Contains(lower, "http2: client connection force closed via clientconn.close") ||
		strings.Contains(lower, "http2: client conn is closed")
}

func waitForCooldown(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// MarkResult records an execution result and notifies hooks.
func (m *Manager) MarkResult(ctx context.Context, result Result) {
	if result.AuthID == "" {
		return
	}

	shouldResumeModel := false
	shouldSuspendModel := false
	suspendReason := ""
	// suspendUntil carries the bounded auto-recovery deadline for suspension
	// reasons that expire on their own. Terminal reasons (unauthorized,
	// model_not_supported, payment_required) stay open-ended.
	var suspendUntil time.Time
	clearModelQuota := false
	setModelQuota := false
	scheduleUnauthorizedRefresh := false
	var authSnapshot *Auth

	m.mu.Lock()
	if auth, ok := m.auths[result.AuthID]; ok && auth != nil {
		now := time.Now()
		responseHeaders := internallogging.GetResponseHeaders(ctx)
		modelState := existingModelState(auth, result.Model)
		auth.recordRecentRequest(now, result.Success)
		if result.Success {
			auth.Success++
		} else {
			auth.Failed++
		}
		wasTerminalUnauthorized := hasUnauthorizedAuthFailure(auth)

		// RetainModelCooldown pins a still-live model cooldown against a success
		// from an execution dispatched before that cooldown was recorded. Such a
		// success predates the failure and proves nothing about recovery, so the
		// state transition it normally causes is skipped entirely.
		retainModelCooldown := result.Model != "" && !wasTerminalUnauthorized && result.ExecutionSeq > 0
		if retainModelCooldown {
			if existing := existingModelState(auth, result.Model); existing != nil && existing.NextRetryAfter.After(now) &&
				existing.cooldownRecordedSeq > 0 && result.ExecutionSeq <= existing.cooldownRecordedSeq {
				modelState = existing
			} else {
				retainModelCooldown = false
			}
		}
		retainAuthCooldown := result.Model == "" && !wasTerminalUnauthorized && result.ExecutionSeq > 0 &&
			isAuthActiveCooldown(auth, now) && auth.cooldownRecordedSeq > 0 && result.ExecutionSeq <= auth.cooldownRecordedSeq

		if result.Success {
			if wasTerminalUnauthorized {
				// A terminal unauthorized credential stays blocked; only the
				// affected model state resets so a rotated token can resume it.
				if result.Model != "" {
					state := ensureModelState(auth, result.Model)
					modelState = state
					resetModelState(state, now)
					auth.UpdatedAt = now
				}
			} else if retainModelCooldown || retainAuthCooldown {
				// Retain a cooldown recorded after this execution was dispatched.
			} else if result.Model != "" {
				state := ensureModelState(auth, result.Model)
				modelState = state
				resetModelState(state, now)
				updateAggregatedAvailability(auth, now)
				if !hasModelError(auth, now) {
					auth.LastError = nil
					auth.StatusMessage = ""
					auth.Status = StatusActive
				}
				auth.UpdatedAt = now
				shouldResumeModel = true
				clearModelQuota = true
			} else {
				clearAuthStateOnSuccess(auth, now)
			}
		} else {
			// Track the access token rejected by upstream so concurrent requests
			// bypass this credential until a refresh succeeds. Marking is not
			// gated on expiry: an unexpired JWT can still be rejected upstream
			// (issue #6742), so the refresh loop must recover it in the background.
			if !wasTerminalUnauthorized && result.Error != nil && !isRequestScopedResultError(result.Error) && (statusCodeFromResult(result.Error) == http.StatusUnauthorized || isUnauthorizedError(result.Error)) && authHasRefreshCredential(auth) {
				if currentToken := authAccessToken(auth); currentToken != "" {
					auth.RejectedAccessToken = currentToken
					auth.UpdatedAt = now
				}
				if auth.NextRefreshAfter.IsZero() {
					if !auth.LastRefreshedAt.IsZero() && now.Sub(auth.LastRefreshedAt) < refreshFailureBackoff {
						auth.NextRefreshAfter = now.Add(refreshFailureBackoff)
					} else {
						auth.NextRefreshAfter = now
					}
				}
				scheduleUnauthorizedRefresh = true
			}
			requestScopedResult := result.Model != "" && isRequestScopedResultError(result.Error)
			if result.Model != "" {
				if !requestScopedResult && !isTransientTransportResultError(result.Error) {
					disableCooling := quotaCooldownDisabledForAuth(auth)
					state := ensureModelState(auth, result.Model)
					modelState = state
					// Normalize a naturally expired credential-quota wrap before
					// applying a new result (issue #6690): reinstate the
					// independent layer (or a clean slate) and drop stale wrap
					// provenance so a future window snapshots fresh state.
					if (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") &&
						!(auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) {
						if shadow := state.credentialQuotaShadow; shadow != nil && isModelStateActiveCooldown(shadow, now) {
							preservedSeq := shadow.cooldownRecordedSeq
							*state = *shadow.cloneShallow()
							state.cooldownRecordedSeq = preservedSeq
						} else {
							resetModelState(state, now)
						}
					}
					state.Unavailable = true
					state.Status = StatusError
					state.UpdatedAt = now
					prevModelRetryAfter := state.NextRetryAfter
					if result.Error != nil {
						state.LastError = cloneError(result.Error)
						state.StatusMessage = result.Error.Message
						if !wasTerminalUnauthorized {
							auth.LastError = cloneError(result.Error)
							auth.StatusMessage = result.Error.Message
						}
					}

					// Two-layer handling (issue #6690): while an auth-level
					// credential quota wraps the credential, a non-credential
					// own failure is applied to the independent layer (shadow)
					// so its deadline/backoff never inherit the propagated
					// quota; the outer fields are then composed from both
					// layers. Credential-scoped failures refresh the outer
					// layer and are never independent.
					savedOuterState := state.cloneShallow()
					ownLayerPending := !result.CredentialScope &&
						auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
					if ownLayerPending {
						if state.credentialQuotaShadow != nil {
							preservedSeq := state.credentialQuotaShadow.cooldownRecordedSeq
							*state = *state.credentialQuotaShadow.cloneShallow()
							state.cooldownRecordedSeq = preservedSeq
						} else {
							fresh := &ModelState{}
							*state = *fresh
						}
					}

					statusCode := statusCodeFromResult(result.Error)
					if isModelSupportResultError(result.Error) {
						if disableCooling {
							state.NextRetryAfter = time.Time{}
						} else if result.RetryAfter != nil && *result.RetryAfter > 0 {
							state.NextRetryAfter = now.Add(*result.RetryAfter)
						} else {
							next := now.Add(12 * time.Hour)
							state.NextRetryAfter = next
						}
						suspendReason = "model_not_supported"
						shouldSuspendModel = true
					} else if isCreditBalanceTooLowResultError(result.Error) {
						// Anthropic reports an exhausted credit balance as 400, but the
						// credential is unusable: cool it down like payment_required so
						// traffic fails over to a funded credential.
						if disableCooling {
							state.NextRetryAfter = time.Time{}
						} else {
							state.NextRetryAfter = now.Add(30 * time.Minute)
						}
						suspendReason = "payment_required"
						shouldSuspendModel = true
					} else {
						switch statusCode {
						case 401:
							if disableCooling {
								state.NextRetryAfter = time.Time{}
							} else {
								next := now.Add(30 * time.Minute)
								state.NextRetryAfter = next
								suspendReason = "unauthorized"
								shouldSuspendModel = true
							}
						case 402, 403:
							if disableCooling {
								state.NextRetryAfter = time.Time{}
							} else {
								next := now.Add(30 * time.Minute)
								state.NextRetryAfter = next
								suspendReason = "payment_required"
								shouldSuspendModel = true
							}
						case 404:
							if disableCooling {
								state.NextRetryAfter = time.Time{}
							} else {
								if result.RetryAfter != nil && *result.RetryAfter > 0 {
									state.NextRetryAfter = now.Add(*result.RetryAfter)
								} else {
									state.NextRetryAfter = now.Add(12 * time.Hour)
								}
								suspendReason = "not_found"
								shouldSuspendModel = true
							}
						case 429:
							var next time.Time
							var credentialNext time.Time
							backoffLevel := state.Quota.BackoffLevel
							if result.CredentialScope {
								backoffLevel = 0
								if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" {
									backoffLevel = auth.Quota.BackoffLevel
								}
							}
							if !disableCooling {
								if result.RetryAfter != nil {
									cooldown := *result.RetryAfter
									if cooldown < minQuotaCooldownFloor {
										cooldown = minQuotaCooldownFloor
									}
									next = now.Add(cooldown).Round(0)
								} else {
									quotaForFailure := state.Quota
									if result.CredentialScope {
										if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" {
											quotaForFailure = auth.Quota
										} else {
											quotaForFailure.NextRecoverAt = time.Time{}
											quotaForFailure.BackoffLevel = 0
										}
									}
									next, backoffLevel = quotaCooldownAfterFailure(quotaForFailure, now)
									if result.CredentialScope {
										credentialNext = next
									}
								}
							}
							state.NextRetryAfter = next
							applyCooldownFields(&state.Quota, QuotaState{
								Exceeded:      true,
								Reason:        "quota",
								NextRecoverAt: next,
								BackoffLevel:  backoffLevel,
							})
							// Non-credential own failures re-derive their independent layer
							// below, so a stale shadow is dropped. A credential-scoped
							// report must not erase an existing independent layer: it only
							// refreshes the propagated outer layer.
							if !result.CredentialScope {
								state.credentialQuotaShadow = nil
							} else if !state.credentialQuotaPropagated && savedOuterState.Quota.Reason != "credential_quota" {
								// First wrap of the reporting model: preserve any live prior
								// own block (including an ordinary model-scoped 429, which
								// quota restoration does not supersede). An outer
								// credential_quota label instead proves a prior wrap whose
								// state must never be snapshotted as independence.
								priorIndependent := prevModelRetryAfter.After(now) && !isDevinQuotaExhaustionMessage(devinStateErrorText(savedOuterState))
								if priorIndependent {
									preserved := savedOuterState.cloneShallow()
									preserved.NextRetryAfter = prevModelRetryAfter
									preserved.Unavailable = true
									preserved.Status = StatusError
									state.credentialQuotaShadow = preserved
								} else {
									state.credentialQuotaShadow = nil
								}
							}
							if result.CredentialScope && !disableCooling {
								for _, otherState := range auth.ModelStates {
									if otherState != nil && otherState != state {
										// Normalize a naturally expired wrap first (issue #6690) so a
										// stale marker cannot suppress snapshotting a fresh block.
										if (otherState.credentialQuotaPropagated || otherState.Quota.Reason == "credential_quota") &&
											!(auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) {
											if shadow := otherState.credentialQuotaShadow; shadow != nil && isModelStateActiveCooldown(shadow, now) {
												preservedSeq := shadow.cooldownRecordedSeq
												*otherState = *shadow.cloneShallow()
												otherState.cooldownRecordedSeq = preservedSeq
											} else {
												resetModelState(otherState, now)
											}
										}
										// On first wrap, preserve the sibling's independent layer
										// beneath the propagated credential quota (issue #6690):
										// a live own block is snapshotted; healthy/propagated-only
										// states get none. The marker keeps repeated propagation
										// from mistaking its own earlier layer for independence.
										alreadyPropagated := otherState.credentialQuotaPropagated ||
											otherState.Quota.Reason == "credential_quota"
										if !alreadyPropagated {
											if isModelStateActiveCooldown(otherState, now) && !isDevinQuotaExhaustionMessage(devinStateErrorText(otherState)) {
												otherState.credentialQuotaShadow = otherState.cloneShallow()
											} else {
												otherState.credentialQuotaShadow = nil
											}
										}
										otherState.credentialQuotaPropagated = true
										otherState.Unavailable = true
										otherState.Status = StatusError
										otherQuotaNext := credentialNext
										if otherState.Quota.Exceeded && otherState.Quota.NextRecoverAt.After(otherQuotaNext) {
											otherQuotaNext = otherState.Quota.NextRecoverAt
										}
										otherRetryAfter := otherQuotaNext
										// Propagation only extends a sibling's still-live
										// per-model deadline; it never shortens one.
										if !otherState.NextRetryAfter.IsZero() && otherState.NextRetryAfter.After(otherRetryAfter) {
											otherRetryAfter = otherState.NextRetryAfter
										}
										otherState.NextRetryAfter = otherRetryAfter
										applyCooldownFields(&otherState.Quota, QuotaState{
											Exceeded:      true,
											Reason:        "credential_quota",
											NextRecoverAt: otherQuotaNext,
											BackoffLevel:  backoffLevel,
										})
									}
								}
								if !wasTerminalUnauthorized {
									auth.Unavailable = true
									authNext := credentialNext
									if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" &&
										auth.Quota.NextRecoverAt.After(authNext) {
										authNext = auth.Quota.NextRecoverAt
									}
									auth.Quota.Exceeded = true
									auth.Quota.Reason = "credential_quota"
									auth.Quota.NextRecoverAt = authNext
									auth.Quota.BackoffLevel = backoffLevel
									auth.NextRetryAfter = authNext
									// The reporting model is now part of the wrap too: mark it
									// so a later credential report from another model cannot
									// snapshot this credential-derived state as independent.
									state.credentialQuotaPropagated = true
								}
							}
							if !disableCooling {
								suspendReason = "quota"
								shouldSuspendModel = true
								setModelQuota = true
								// Quota cooldowns expire within the model quota
								// window, so the model listing must come back
								// without waiting for a later successful request.
								if !state.NextRetryAfter.IsZero() {
									suspendUntil = state.NextRetryAfter
								} else {
									suspendUntil = now.Add(quotaSuspendWindow)
								}
							}
						case 408, 500, 502, 503, 504, 520, 521, 522, 523, 524, 525, 526:
							state.NextRetryAfter = recoverableFailureRetryAfterWithHint(now, result.RetryAfter, disableCooling)
							state.Unavailable = !state.NextRetryAfter.IsZero()
						default:
							state.NextRetryAfter = time.Time{}
						}
					}

					// A later failure only extends a still-live cooldown; it never
					// shortens one. A deliberate zero write (disableCooling) still
					// clears the deadline.
					if !state.NextRetryAfter.IsZero() && prevModelRetryAfter.After(state.NextRetryAfter) && prevModelRetryAfter.After(now) {
						state.NextRetryAfter = prevModelRetryAfter
					}

					// Capture the dispatch watermark of the cooldown just recorded.
					cooldownSeq := m.currentExecutionSeq()
					state.cooldownRecordedSeq = cooldownSeq

					auth.Status = StatusError
					auth.UpdatedAt = now
					updateAggregatedAvailability(auth, now)
				}
			} else {
				if !wasTerminalUnauthorized {
					applyAuthFailureState(auth, result.Error, result.RetryAfter, now)
					auth.cooldownRecordedSeq = m.currentExecutionSeq()
				}
			}
		}

		if wasTerminalUnauthorized {
			auth.Unavailable = true
			auth.Status = StatusError
			auth.NextRefreshAfter = time.Time{}
			auth.NextRetryAfter = time.Time{}
			auth.UpdatedAt = now
		}

		if !result.SkipQuotaObservation {
			auth.Quota.ObserveResponseHeadersForProvider(result.Provider, responseHeaders, now)
			if modelState != nil {
				modelState.Quota.ObserveResponseHeadersForProvider(result.Provider, responseHeaders, now)
			}
		}

		// Persist failures stay non-fatal, but must not be silent: execution
		// results (cooldowns, token rotations) only exist in memory until persisted.
		if errPersist := m.persist(ctx, auth); errPersist != nil {
			log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("failed to persist updated auth %s (%s): %v", auth.Provider, auth.ID, errPersist)
		}
		authSnapshot = auth.Clone()
	}
	m.mu.Unlock()
	if m.scheduler != nil && authSnapshot != nil {
		// Model-scoped results only touch the affected shard; auth-level results
		// are credential-scoped and re-sync every shard.
		credentialScopedResult := result.Model == "" || scheduleUnauthorizedRefresh
		var targetModels []string
		if !credentialScopedResult && result.Model != "" {
			if modelKey := canonicalModelKey(result.Model); modelKey != "" {
				targetModels = append(targetModels, modelKey)
			}
		}
		m.scheduler.upsertAuthResult(authSnapshot, targetModels, credentialScopedResult)
	}
	if scheduleUnauthorizedRefresh {
		// The rejected token invalidates the cached refresh decision; queue a
		// reschedule so the background loop re-evaluates this credential now.
		m.queueRefreshReschedule(result.AuthID)
	}

	if clearModelQuota && result.Model != "" {
		registry.GetGlobalRegistry().ClearModelQuotaExceeded(result.AuthID, result.Model)
	}
	if setModelQuota && result.Model != "" {
		registry.GetGlobalRegistry().SetModelQuotaExceeded(result.AuthID, result.Model)
	}
	if shouldResumeModel {
		registry.GetGlobalRegistry().ResumeClientModel(result.AuthID, result.Model)
	} else if shouldSuspendModel {
		if suspendUntil.IsZero() {
			registry.GetGlobalRegistry().SuspendClientModel(result.AuthID, result.Model, suspendReason)
		} else {
			registry.GetGlobalRegistry().SuspendClientModelUntil(result.AuthID, result.Model, suspendReason, suspendUntil)
		}
	}

	if result.IsAuto && result.Model != "" {
		util.MarkAutoModelResult(result.Provider, result.Model, result.AuthID, result.Success)
		if !result.Success {
			registry.GetGlobalRegistry().DisableAutoModel(result.Model, result.AuthID)
		} else {
			registry.GetGlobalRegistry().EnableAutoModel(result.Model, result.AuthID)
		}
	}

	m.publishErrorEvent(result, authSnapshot)
	m.hook.OnResult(ctx, result)
}

// quotaSuspendWindow mirrors the registry's model quota recovery window so a
// quota suspension expires no later than the quota mark itself.
const quotaSuspendWindow = 5 * time.Minute

// nextExecutionSeq stamps a new upstream dispatch with the next monotonic
// execution sequence. The stamp travels on the execution's Result so that
// MarkResult can order the execution against cooldowns recorded meanwhile.
func (m *Manager) nextExecutionSeq() uint64 {
	if m == nil {
		return 0
	}
	return m.executionSeq.Add(1)
}

// currentExecutionSeq returns the latest execution sequence issued so far.
// Capturing it as the cooldown watermark when a cooldown is recorded marks
// every execution dispatched up to that moment as predating the cooldown.
func (m *Manager) currentExecutionSeq() uint64 {
	if m == nil {
		return 0
	}
	return m.executionSeq.Load()
}

// isAuthActiveCooldown reports whether the auth carries a still-live
// auth-level cooldown recorded without a model key.
func isAuthActiveCooldown(auth *Auth, now time.Time) bool {
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
		return false
	}
	if !auth.NextRetryAfter.IsZero() && auth.NextRetryAfter.After(now) {
		return true
	}
	if !auth.Quota.NextRecoverAt.IsZero() && auth.Quota.NextRecoverAt.After(now) {
		return true
	}
	if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.IsZero() {
		return true
	}
	return false
}

// canonicalModelLookupKey normalizes a model key for case-insensitive comparison.
// The stored key casing is preserved; only lookups fold case so the same model
// spelled differently shares one cooldown entry.
func canonicalModelLookupKey(model string) string {
	return strings.ToLower(canonicalModelKey(model))
}

// sameCanonicalModelKey reports whether two model spellings resolve to the same
// model once case and thinking suffixes are folded.
func sameCanonicalModelKey(a, b string) bool {
	keyA := canonicalModelLookupKey(a)
	return keyA != "" && keyA == canonicalModelLookupKey(b)
}

func existingModelState(auth *Auth, model string) *ModelState {
	model = canonicalModelKey(model)
	if auth == nil || model == "" || len(auth.ModelStates) == 0 {
		return nil
	}
	if state, ok := auth.ModelStates[model]; ok && state != nil {
		return state
	}
	// Fall back to a case-insensitive match so cooldowns recorded under a
	// different spelling of the same model are not lost.
	lookupKey := canonicalModelLookupKey(model)
	if lookupKey == "" {
		return nil
	}
	for stateModel, state := range auth.ModelStates {
		if state != nil && canonicalModelLookupKey(stateModel) == lookupKey {
			return state
		}
	}
	return nil
}

func ensureModelState(auth *Auth, model string) *ModelState {
	model = canonicalModelKey(model)
	if auth == nil || model == "" {
		return nil
	}
	if auth.ModelStates == nil {
		auth.ModelStates = make(map[string]*ModelState)
	}
	if state, ok := auth.ModelStates[model]; ok && state != nil {
		return state
	}
	// Reuse an existing entry that only differs by casing instead of creating a
	// second cooldown entry for the same model.
	lookupKey := canonicalModelLookupKey(model)
	for stateModel, state := range auth.ModelStates {
		if canonicalModelLookupKey(stateModel) == lookupKey && state != nil {
			return state
		}
	}
	state := &ModelState{Status: StatusActive}
	auth.ModelStates[model] = state
	return state
}

func resetModelState(state *ModelState, now time.Time) {
	if state == nil {
		return
	}
	state.Unavailable = false
	state.Status = StatusActive
	state.StatusMessage = ""
	state.NextRetryAfter = time.Time{}
	state.LastError = nil
	state.cooldownRecordedSeq = 0
	applyCooldownFields(&state.Quota, QuotaState{})
	state.UpdatedAt = now
}

func modelStateIsClean(state *ModelState) bool {
	if state == nil {
		return true
	}
	if state.Status != StatusActive {
		return false
	}
	if state.Unavailable || state.StatusMessage != "" || !state.NextRetryAfter.IsZero() || state.LastError != nil {
		return false
	}
	if state.Quota.Exceeded || state.Quota.Reason != "" || !state.Quota.NextRecoverAt.IsZero() || state.Quota.BackoffLevel != 0 {
		return false
	}
	return true
}

func updateAggregatedAvailability(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	// A terminal unauthorized credential stays blocked until its tokens change.
	// Model-level results must not make it selectable again.
	if hasUnauthorizedAuthFailure(auth) {
		auth.Unavailable = true
		return
	}
	if len(auth.ModelStates) == 0 {
		clearAggregatedAvailability(auth)
		return
	}
	allUnavailable := true
	earliestRetry := time.Time{}
	quotaExceeded := false
	quotaRecover := time.Time{}
	maxBackoffLevel := 0
	hasState := false
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		hasState = true
		stateUnavailable := false
		if state.Status == StatusDisabled {
			stateUnavailable = true
		} else if state.Unavailable {
			if state.NextRetryAfter.IsZero() {
				stateUnavailable = false
			} else if state.NextRetryAfter.After(now) {
				stateUnavailable = true
				if earliestRetry.IsZero() || state.NextRetryAfter.Before(earliestRetry) {
					earliestRetry = state.NextRetryAfter
				}
			} else {
				state.Unavailable = false
				state.NextRetryAfter = time.Time{}
			}
		}
		if !stateUnavailable {
			allUnavailable = false
		}
		if state.Quota.Exceeded {
			quotaExceeded = true
			if quotaRecover.IsZero() || (!state.Quota.NextRecoverAt.IsZero() && state.Quota.NextRecoverAt.Before(quotaRecover)) {
				quotaRecover = state.Quota.NextRecoverAt
			}
			if state.Quota.BackoffLevel > maxBackoffLevel {
				maxBackoffLevel = state.Quota.BackoffLevel
			}
		}
	}
	if !hasState {
		clearAggregatedAvailability(auth)
		return
	}
	auth.Unavailable = allUnavailable
	if allUnavailable {
		auth.NextRetryAfter = earliestRetry
	} else {
		auth.NextRetryAfter = time.Time{}
	}
	if quotaExceeded {
		auth.Quota.Exceeded = true
		auth.Quota.Reason = "quota"
		auth.Quota.NextRecoverAt = quotaRecover
		auth.Quota.BackoffLevel = maxBackoffLevel
	} else {
		auth.Quota.Exceeded = false
		auth.Quota.Reason = ""
		auth.Quota.NextRecoverAt = time.Time{}
		auth.Quota.BackoffLevel = 0
	}
}

func clearAggregatedAvailability(auth *Auth) {
	if auth == nil {
		return
	}
	auth.Unavailable = false
	auth.NextRetryAfter = time.Time{}
	applyCooldownFields(&auth.Quota, QuotaState{})
}

func hasModelError(auth *Auth, now time.Time) bool {
	if auth == nil || len(auth.ModelStates) == 0 {
		return false
	}
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if state.LastError != nil {
			return true
		}
		if state.Status == StatusError {
			if state.Unavailable && (state.NextRetryAfter.IsZero() || state.NextRetryAfter.After(now)) {
				return true
			}
		}
	}
	return false
}

func clearAuthStateOnSuccess(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	if hasUnauthorizedAuthFailure(auth) {
		auth.Unavailable = true
		return
	}
	auth.Unavailable = false
	auth.Status = StatusActive
	auth.StatusMessage = ""
	auth.Quota.Exceeded = false
	auth.Quota.Reason = ""
	auth.Quota.NextRecoverAt = time.Time{}
	auth.Quota.BackoffLevel = 0
	auth.LastError = nil
	auth.NextRetryAfter = time.Time{}
	auth.cooldownRecordedSeq = 0
	auth.UpdatedAt = now
}

func cloneError(err *Error) *Error {
	if err == nil {
		return nil
	}
	return &Error{
		Code:       err.Code,
		Message:    err.Message,
		Retryable:  err.Retryable,
		HTTPStatus: err.HTTPStatus,
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func statusCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	type statusCoder interface {
		StatusCode() int
	}
	var sc statusCoder
	if errors.As(err, &sc) && sc != nil {
		return sc.StatusCode()
	}
	return 0
}

func isRequestScopedError(err error) bool {
	if err == nil {
		return false
	}
	var requestErr cliproxyexecutor.RequestScopedError
	return errors.As(err, &requestErr) && requestErr != nil && requestErr.IsRequestScoped()
}

func isUnauthorizedError(err error) bool {
	if err == nil {
		return false
	}
	if statusCodeFromError(err) == http.StatusUnauthorized {
		return true
	}
	raw := strings.ToLower(err.Error())
	return strings.Contains(raw, "status 401") || strings.Contains(raw, "401 unauthorized")
}

func hasUnauthorizedAuthFailure(auth *Auth) bool {
	if auth == nil || auth.LastError == nil {
		return false
	}
	if auth.Unavailable && auth.Status == StatusError && auth.NextRefreshAfter.IsZero() && auth.NextRetryAfter.IsZero() &&
		(auth.LastError.StatusCode() == http.StatusUnauthorized || strings.EqualFold(auth.LastError.Code, "unauthorized")) {
		return true
	}
	return false
}

// HasUnauthorizedAuthFailure reports whether the auth has a terminal unauthorized error
// with no pending refresh scheduled.
func HasUnauthorizedAuthFailure(auth *Auth) bool {
	return hasUnauthorizedAuthFailure(auth)
}

// authHasUnchangedRejectedRefreshToken reports whether the credential still holds
// the refresh token an upstream already rejected, so retrying cannot succeed
// until the operator re-authenticates. Credentials without any refresh token are
// excluded: those are API-key style credentials that never renew.
func authHasUnchangedRejectedRefreshToken(auth *Auth) bool {
	if auth == nil {
		return false
	}
	outerRT := authRefreshToken(auth)
	if outerRT == "" {
		return false
	}
	return auth.RejectedRefreshToken == outerRT
}

func hasDisabledInvalidGrantFailure(auth *Auth) bool {
	if auth == nil {
		return false
	}
	isDisabled := auth.Disabled || auth.Status == StatusDisabled
	if !isDisabled {
		return false
	}
	if auth.LastError != nil && (isInvalidGrantResultError(auth.LastError) || isInvalidGrantErrorMessage(auth.LastError.Message) || isInvalidGrantErrorMessage(auth.LastError.Code)) {
		return true
	}
	return false
}

// HasDisabledInvalidGrantFailure reports whether the auth is disabled and has encountered an invalid_grant error.
func HasDisabledInvalidGrantFailure(auth *Auth) bool {
	return hasDisabledInvalidGrantFailure(auth)
}

// CredentialsChanged reports whether authentication credentials (tokens or API keys)
// differ between two Auth records.
func CredentialsChanged(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil {
		return false
	}
	if authAccessToken(existing) != authAccessToken(incoming) {
		return true
	}
	if authRefreshToken(existing) != authRefreshToken(incoming) {
		return true
	}
	existingIDToken := authMetadataString(existing, "id_token")
	if existingIDToken == "" {
		existingIDToken = authMetadataString(existing, "idToken")
	}
	incomingIDToken := authMetadataString(incoming, "id_token")
	if incomingIDToken == "" {
		incomingIDToken = authMetadataString(incoming, "idToken")
	}
	if existingIDToken != incomingIDToken {
		return true
	}
	existingKey := ""
	if existing.Attributes != nil {
		existingKey = existing.Attributes[AttributeAPIKey]
	}
	if existingKey == "" {
		existingKey = authMetadataString(existing, "api_key")
	}
	incomingKey := ""
	if incoming.Attributes != nil {
		incomingKey = incoming.Attributes[AttributeAPIKey]
	}
	if incomingKey == "" {
		incomingKey = authMetadataString(incoming, "api_key")
	}
	if existingKey != incomingKey {
		return true
	}
	return false
}

// ClearUnauthorizedModelStates resets model states whose last error was an unauthorized failure.
func ClearUnauthorizedModelStates(auth *Auth, now time.Time) []string {
	return clearUnauthorizedModelStates(auth, now)
}

func clearUnauthorizedModelStates(auth *Auth, now time.Time) []string {
	if auth == nil || len(auth.ModelStates) == 0 {
		return nil
	}
	var resumed []string
	anyChanged := false
	for model, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		isUnauth := false
		if state.LastError != nil {
			if state.LastError.StatusCode() == http.StatusUnauthorized || strings.EqualFold(state.LastError.Code, "unauthorized") || isUnauthorizedError(state.LastError) {
				isUnauth = true
			}
		}
		if !isUnauth && strings.Contains(strings.ToLower(state.StatusMessage), "unauthorized") {
			isUnauth = true
		}
		if !isUnauth {
			continue
		}
		anyChanged = true
		if state.Quota.Exceeded && (state.Quota.NextRecoverAt.IsZero() || state.Quota.NextRecoverAt.After(now)) {
			// A still-active quota cooldown describes the model, not the rejected
			// token; keep it instead of resuming the model immediately.
			state.LastError = nil
			if strings.Contains(strings.ToLower(state.StatusMessage), "unauthorized") {
				state.StatusMessage = state.Quota.Reason
			}
			state.UpdatedAt = now
			continue
		}
		resetModelState(state, now)
		resumed = append(resumed, model)
	}
	if anyChanged {
		updateAggregatedAvailability(auth, now)
	}
	return resumed
}

// latestCooldownCandidateCauseAndSignals returns the most recent recorded
// upstream error and its associated rate-limit signals from the same candidate,
// ensuring consistency between the error body and the 429 headers.
func latestCooldownCandidateCauseAndSignals(auths []*Auth, model string) (error, map[string]string) {
	var latestErr error
	var latestSignals map[string]string
	var latestTime time.Time
	for _, candidate := range auths {
		if candidate == nil {
			continue
		}
		cause := cooldownCauseForAuth(candidate, model)
		if cause == nil {
			continue
		}
		if latestErr == nil || cause.updatedAt.After(latestTime) {
			latestTime = cause.updatedAt
			latestErr = cause.err
			latestSignals = candidate.Quota.Signals
		}
	}
	return latestErr, latestSignals
}

// latestUnauthorizedCandidateError returns the most recent unauthorized
// failure error among the given candidates, for use as a terminal error cause.
func latestUnauthorizedCandidateError(auths []*Auth) error {
	var latestTime time.Time
	var latestAuthID string
	var latestErr error

	for _, candidate := range auths {
		if candidate == nil || !hasUnauthorizedAuthFailure(candidate) {
			continue
		}
		curTime := candidate.UpdatedAt
		if candidate.LastError != nil {
			if latestErr == nil || curTime.After(latestTime) || (curTime.Equal(latestTime) && candidate.ID > latestAuthID) {
				latestTime = curTime
				latestAuthID = candidate.ID
				latestErr = candidate.LastError
			}
		}
	}
	return latestErr
}

func refreshErrorFromError(err error) *Error {
	if err == nil {
		return nil
	}
	statusCode := statusCodeFromError(err)
	if statusCode == 0 && isUnauthorizedError(err) {
		statusCode = http.StatusUnauthorized
	}
	authErr := &Error{Message: err.Error(), HTTPStatus: statusCode}
	if statusCode == http.StatusUnauthorized {
		authErr.Code = "unauthorized"
		authErr.Retryable = false
	}
	return authErr
}

func retryAfterFromError(err error) *time.Duration {
	if err == nil {
		return nil
	}
	type retryAfterProvider interface {
		RetryAfter() *time.Duration
	}
	rap, ok := err.(retryAfterProvider)
	if !ok || rap == nil {
		return nil
	}
	retryAfter := rap.RetryAfter()
	if retryAfter == nil {
		return nil
	}
	return retryAfter
}

func statusCodeFromResult(err *Error) int {
	if err == nil {
		return 0
	}
	return err.StatusCode()
}

func isModelSupportErrorMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	patterns := [...]string{
		"model_not_supported",
		"requested model is not supported",
		"requested model is unsupported",
		"requested model is unavailable",
		"model is not supported",
		"model not supported",
		"unsupported model",
		"model unavailable",
		"not available for your plan",
		"not available for your account",
	}
	for _, pattern := range patterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

func isModelSupportError(err error) bool {
	if err == nil {
		return false
	}
	if isExplicitModelNotFoundError(err) {
		return true
	}
	status := statusCodeFromError(err)
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusNotFound {
		return false
	}
	return isModelSupportErrorMessage(err.Error())
}

func isModelSupportResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if isExplicitModelNotFoundError(err) {
		return true
	}
	status := statusCodeFromResult(err)
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusNotFound {
		return false
	}
	return isModelSupportErrorMessage(err.Message)
}

func isInvalidGrantErrorMessage(message string) bool {
	return strings.Contains(strings.ToLower(message), "invalid_grant")
}

// isTerminalRefreshGrantMessage reports refresh failures that cannot recover
// without a new sign-in. Anthropic reports an expired refresh token as
// {"error": "invalid_grant", "error_description": "Refresh token expired"},
// which must stop the retry schedule instead of backing off forever.
func isTerminalRefreshGrantMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, token := range []string{
		"refresh_outcome_unknown",
		"refresh_token_reused",
		"refresh_token_expired",
		"refresh token expired",
		"refresh_token_invalidated",
		"token_revoked",
		"invalid_client",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

// terminalRefreshErrorCode normalizes a terminal refresh failure to a stable
// machine-readable code.
func terminalRefreshErrorCode(message string, statusCode int) string {
	lower := strings.ToLower(message)
	if strings.Contains(lower, "refresh token expired") {
		return "refresh_token_expired"
	}
	if statusCode > 0 && isInvalidGrantErrorMessage(lower) {
		return "invalid_grant"
	}
	return "unauthorized"
}

// isCountTokensEndpointNotFoundError reports whether a count_tokens failure means
// the upstream simply has no such endpoint or capability. Those responses must
// stay availability-neutral so repeated probes never suspend inference.
func isCountTokensEndpointNotFoundError(err error, requestedModel string) bool {
	if err == nil {
		return false
	}
	if isExplicitModelNotFoundError(err) {
		return false
	}
	status := statusCodeFromError(err)
	if status == http.StatusNotFound {
		return true
	}
	if isCredentialScopedError(err) || isInvalidGrantError(err) || isCreditBalanceTooLowError(err) || isModelSupportErrorMessage(err.Error()) {
		return false
	}
	switch status {
	case http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

// isCreditBalanceTooLowError reports the Anthropic 400 raised when a credential's
// API credit is exhausted.
func isCreditBalanceTooLowError(err error) bool {
	if err == nil {
		return false
	}
	return clienterror.IsCreditBalanceTooLow(statusCodeFromError(err), err)
}

func isInvalidGrantError(err error) bool {
	if err == nil {
		return false
	}
	if !isInvalidGrantErrorMessage(err.Error()) {
		return false
	}
	status := statusCodeFromError(err)
	if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == 0 {
		return true
	}
	return false
}

func isInvalidGrantResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if !isInvalidGrantErrorMessage(err.Code) && !isInvalidGrantErrorMessage(err.Message) {
		return false
	}
	status := statusCodeFromResult(err)
	if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == 0 {
		return true
	}
	return false
}

// isCreditBalanceTooLowResultError reports the Anthropic 400 raised when a
// credential's API credit is exhausted, so it is treated as payment_required
// instead of a caller request fault.
func isCreditBalanceTooLowResultError(err *Error) bool {
	if err == nil {
		return false
	}
	status := statusCodeFromResult(err)
	if clienterror.IsCreditBalanceTooLow(status, err) {
		return true
	}
	if err.Message != "" {
		return clienterror.IsCreditBalanceTooLow(status, errors.New(err.Message))
	}
	return false
}

func isCloudflareChallengeErrorMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	return strings.Contains(lower, "challenge-platform") ||
		strings.Contains(lower, "cf-mitigated") ||
		strings.Contains(lower, "cloudflare challenge") ||
		(strings.Contains(lower, "just a moment") && strings.Contains(lower, "cloudflare"))
}

// isCloudflareChallengeResultError checks whether err is a Cloudflare bot/waf challenge.
// Responses with HTTP status >= 500 represent upstream gateway/origin failures
// (such as Cloudflare 520-526) and are excluded from challenge classification.
func isCloudflareChallengeResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if status := statusCodeFromResult(err); status >= 500 {
		return false
	}
	return isCloudflareChallengeErrorMessage(err.Message)
}

// isModelNotFoundIdentifier reports whether the structured error code explicitly
// identifies a missing or unknown model.
func isModelNotFoundIdentifier(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "model_not_found", "model_not_found_error", "unknown_model":
		return true
	default:
		return false
	}
}

// isExplicitModelNotFoundMessage reports whether the message carries an explicit
// model-not-found indication. References to the request body ("model not found
// in request body") describe caller input, not credential-model capability.
func isExplicitModelNotFoundMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "in request") || strings.Contains(lower, "in body") || strings.Contains(lower, "request body") {
		return false
	}
	if clienterror.HasModelNotFoundCodeBody(message) {
		return true
	}
	normalized := strings.NewReplacer("-", "_").Replace(lower)
	return strings.Contains(normalized, "model_not_found") || strings.Contains(normalized, "unknown_model")
}

// isExplicitModelNotFoundError reports whether the error explicitly identifies a
// missing or unknown model, either through a structured error code or a
// structured/plain-text message body.
func isExplicitModelNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		if isModelNotFoundIdentifier(authErr.Code) || isExplicitModelNotFoundMessage(authErr.Message) || isExplicitModelNotFoundMessage(authErr.Error()) {
			return true
		}
	}
	return isExplicitModelNotFoundMessage(err.Error())
}

func isRequestScopedNotFoundMessage(message string) bool {
	if message == "" {
		return false
	}
	lower := strings.ToLower(message)
	return strings.Contains(lower, "item with id") &&
		strings.Contains(lower, "not found") &&
		strings.Contains(lower, "items are not persisted when `store` is set to false")
}

func isRequestScopedNotFoundResultError(err *Error) bool {
	if err == nil || statusCodeFromResult(err) != http.StatusNotFound {
		return false
	}
	return isRequestScopedNotFoundMessage(err.Message)
}

func isRequestScopedResultError(err *Error) bool {
	return err != nil && (err.IsRequestScoped() || isRequestScopedNotFoundResultError(err))
}

// isRequestInvalidError returns true if the error represents a client request
// error that should not be retried. Specifically, it treats 400 responses with
// "invalid_request_error", request-scoped 404 item misses caused by `store=false`,
// and all 422 responses as request-shape failures, where switching auths or
// pooled upstream models will not help. Model-support errors are excluded so
// routing can fall through to another auth or upstream.
func isRequestInvalidError(err error) bool {
	if err == nil {
		return false
	}
	if isRequestScopedError(err) {
		return true
	}
	if isModelSupportError(err) {
		return false
	}
	// Structured upstream error codes/type identifiers (cyber_policy,
	// context_length_exceeded, invalid_prompt, ...) mark the request itself as the
	// fault regardless of the transport status, so the credential must not be
	// rotated or penalized for them.
	if clienterror.IsRequestFault(0, err) {
		return true
	}
	status := statusCodeFromError(err)
	switch status {
	case http.StatusBadRequest:
		msg := err.Error()
		return strings.Contains(msg, "invalid_request_error") ||
			strings.Contains(msg, "bad_request_error") ||
			strings.Contains(msg, "INVALID_ARGUMENT") ||
			strings.Contains(msg, "FAILED_PRECONDITION")
	case http.StatusNotFound:
		return isRequestScopedNotFoundMessage(err.Error())
	case http.StatusUnprocessableEntity:
		return true
	default:
		// Upstream 5xx internal failures (e.g. Gemini 500 "status":"UNKNOWN")
		// are not request faults: the request must fall through to the next
		// credential and the cooldown lands on the (credential, model) pair.
		return false
	}
}

func applyAuthFailureState(auth *Auth, resultErr *Error, retryAfter *time.Duration, now time.Time) {
	if auth == nil {
		return
	}
	prevAuthRetryAfter := auth.NextRetryAfter
	if isRequestScopedResultError(resultErr) {
		// The request itself is at fault (e.g. cyber_policy, context_length_exceeded,
		// store=false item miss). The credential stays healthy: do not mark it
		// unavailable or set a cooldown. Record the client-side fault so management
		// UIs can distinguish "key is fine, request was rejected" from a bad key.
		auth.Status = StatusActive
		auth.Unavailable = false
		auth.UpdatedAt = now
		if resultErr != nil && resultErr.Message != "" {
			auth.StatusMessage = "request fault (client-side): " + resultErr.Message
			auth.LastError = cloneError(resultErr)
		}
		return
	}
	disableCooling := quotaCooldownDisabledForAuth(auth)
	auth.Unavailable = true
	auth.Status = StatusError
	auth.UpdatedAt = now
	if resultErr != nil {
		auth.LastError = cloneError(resultErr)
		if resultErr.Message != "" {
			auth.StatusMessage = resultErr.Message
		}
	}
	if resultErr != nil && resultErr.Code == tosViolationErrorCode {
		// Terminal: the provider refused inference for this credential's
		// account. Disable it so traffic fails over permanently instead of
		// retrying a cooldown that will never clear.
		auth.Status = StatusDisabled
		auth.Unavailable = true
		auth.Disabled = true
		auth.NextRetryAfter = time.Time{}
		auth.StatusMessage = "tos_violation"
		auth.UpdatedAt = now
		return
	}
	statusCode := statusCodeFromResult(resultErr)
	switch statusCode {
	case 401:
		auth.StatusMessage = "unauthorized"
		if disableCooling {
			auth.NextRetryAfter = time.Time{}
		} else {
			auth.NextRetryAfter = now.Add(30 * time.Minute)
		}
	case 402, 403:
		auth.StatusMessage = "payment_required"
		if disableCooling {
			auth.NextRetryAfter = time.Time{}
		} else {
			auth.NextRetryAfter = now.Add(30 * time.Minute)
		}
	case 404:
		auth.StatusMessage = "not_found"
		if disableCooling {
			auth.NextRetryAfter = time.Time{}
		} else if retryAfter != nil && *retryAfter > 0 {
			auth.NextRetryAfter = now.Add(*retryAfter)
		} else {
			auth.NextRetryAfter = now.Add(12 * time.Hour)
		}
	case 429:
		auth.StatusMessage = "quota exhausted"
		auth.Quota.Exceeded = true
		auth.Quota.Reason = "quota"
		var next time.Time
		if !disableCooling {
			if retryAfter != nil {
				cooldown := *retryAfter
				if cooldown < minQuotaCooldownFloor {
					cooldown = minQuotaCooldownFloor
				}
				next = now.Add(cooldown).Round(0)
			} else {
				cooldown, nextLevel := nextQuotaCooldown(auth.Quota.BackoffLevel, disableCooling)
				if cooldown > 0 {
					next = now.Add(cooldown).Round(0)
				}
				auth.Quota.BackoffLevel = nextLevel
			}
		}
		auth.Quota.NextRecoverAt = next
		auth.NextRetryAfter = next
	case 408, 500, 502, 503, 504, 520, 521, 522, 523, 524, 525, 526:
		auth.StatusMessage = "transient upstream error"
		auth.NextRetryAfter = recoverableFailureRetryAfterWithHint(now, retryAfter, disableCooling)
		auth.Unavailable = !auth.NextRetryAfter.IsZero()
	default:
		if auth.StatusMessage == "" {
			auth.StatusMessage = "request failed"
		}
	}
	// A later failure only extends a still-live credential cooldown; a
	// deliberate zero write (disableCooling) still clears it.
	if !auth.NextRetryAfter.IsZero() && prevAuthRetryAfter.After(auth.NextRetryAfter) && prevAuthRetryAfter.After(now) {
		auth.NextRetryAfter = prevAuthRetryAfter
	}
}

// nextQuotaCooldown returns the next cooldown duration and updated backoff level for repeated quota errors.
// quotaCooldownAfterFailure computes the next quota cooldown deadline and
// backoff level from the failure's effective quota view. A still-live
// NextRecoverAt keeps its deadline and level; otherwise the standard
// backoff ladder applies.
func quotaCooldownAfterFailure(quota QuotaState, now time.Time) (time.Time, int) {
	if quota.NextRecoverAt.After(now) {
		return quota.NextRecoverAt, quota.BackoffLevel
	}
	cooldown, nextLevel := nextQuotaCooldown(quota.BackoffLevel, false)
	var next time.Time
	if cooldown > 0 {
		next = now.Add(cooldown).Round(0)
	}
	return next, nextLevel
}

// devinStateErrorText returns the human-readable error text recorded on a
// model state, used to tell Devin's explicit quota-exhaustion message apart
// from other failure kinds.
func devinStateErrorText(state *ModelState) string {
	if state == nil {
		return ""
	}
	if state.LastError != nil && strings.TrimSpace(state.LastError.Message) != "" {
		return state.LastError.Message
	}
	return state.StatusMessage
}

func nextQuotaCooldown(prevLevel int, disableCooling bool) (time.Duration, int) {
	if prevLevel < 0 {
		prevLevel = 0
	}
	if disableCooling {
		return 0, prevLevel
	}
	cooldown := max(quotaBackoffBase*time.Duration(1<<prevLevel), quotaBackoffBase)
	if cooldown >= quotaBackoffMax {
		return quotaBackoffMax, prevLevel
	}
	return cooldown, prevLevel + 1
}

// List returns all auth entries currently known by the manager.
func (m *Manager) List() []*Auth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := make([]*Auth, 0, len(m.auths))
	for _, auth := range m.auths {
		list = append(list, auth.Clone())
	}
	return list
}

// HighestAvailablePriorityForModel reports the highest currently available auth priority
// backing the requested model. The bool result is false when no eligible auth exists.
func (m *Manager) HighestAvailablePriorityForModel(handlerType, model string) (int, bool) {
	if m == nil {
		return 0, false
	}
	registryRef := registry.GetGlobalRegistry()
	now := time.Now()
	bestPriority := 0
	found := false

	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled {
			continue
		}
		providerKey := strings.TrimSpace(strings.ToLower(auth.Provider))
		if handlerType != "" && providerKey != strings.TrimSpace(strings.ToLower(handlerType)) {
			continue
		}
		if !m.authSupportsRouteModel(registryRef, auth, model) {
			continue
		}
		checkModel := m.selectionModelForAuth(auth, model)
		blocked, _, _ := isAuthBlockedForModel(auth, checkModel, now)
		if blocked {
			continue
		}
		priority := authPriority(auth)
		if !found || priority > bestPriority {
			bestPriority = priority
			found = true
		}
	}
	return bestPriority, found
}

// GetByID retrieves an auth entry by its ID.

func (m *Manager) GetByID(id string) (*Auth, bool) {
	if id == "" {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	auth, ok := m.auths[id]
	if !ok {
		return nil, false
	}
	return auth.Clone(), true
}

// GetByFileName retrieves an auth entry by its backing file name.
func (m *Manager) GetByFileName(fileName string) (*Auth, bool) {
	fileName = strings.TrimSpace(fileName)
	if fileName == "" || m == nil {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil {
			continue
		}
		if strings.TrimSpace(auth.FileName) == fileName {
			return auth.Clone(), true
		}
	}
	return nil, false
}

// GetByIndex retrieves an auth entry whose stable index matches the given index.
func (m *Manager) GetByIndex(index string) (*Auth, bool) {
	index = strings.TrimSpace(index)
	if index == "" || m == nil {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil {
			continue
		}
		if authIndexMatches(auth, index) {
			return auth.Clone(), true
		}
	}
	return nil, false
}

// authIndexMatches reports whether the auth's stable index equals the given
// index, computing it read-only when the cached value is not yet assigned.
func authIndexMatches(auth *Auth, index string) bool {
	if auth.Index != "" {
		return auth.Index == index
	}
	seed := auth.indexSeed()
	return seed != "" && stableAuthIndex(seed) == index
}

// GetExecutionSessionAuthByID retrieves a Home runtime auth scoped to an execution session.
func (m *Manager) GetExecutionSessionAuthByID(sessionID string, authID string) (*Auth, bool) {
	sessionID = strings.TrimSpace(sessionID)
	authID = strings.TrimSpace(authID)
	if m == nil || sessionID == "" || authID == "" {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	sessionAuths := m.homeRuntimeAuths[sessionID]
	auth := sessionAuths[authID]
	if auth == nil {
		return nil, false
	}
	return auth.Clone(), true
}

// canonicalSchedulingProvider normalizes a provider key for scheduling comparisons.
// Kimi dual-domain aliases collapse onto their canonical executor keys:
// "kimi.com" -> "kimi" and "kimi.ai" -> "kimi-ai".
func canonicalSchedulingProvider(key string) string {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "kimi.com":
		return "kimi"
	case "kimi.ai":
		return "kimi-ai"
	default:
		return lower
	}
}

// executorLocked resolves the registered provider executor while the manager lock
// is held. Kimi alias providers ("kimi-ai", "kimi.ai", "kimi.com") fall back to
// the shared "kimi" executor registration.
func (m *Manager) executorLocked(provider string) (ProviderExecutor, bool) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil, false
	}

	executor, okExecutor := m.executors[provider]
	if !okExecutor {
		lowerProvider := strings.ToLower(provider)
		if lowerProvider != provider {
			executor, okExecutor = m.executors[lowerProvider]
		}
	}
	if !okExecutor {
		switch strings.ToLower(provider) {
		case "kimi-ai", "kimi.ai", "kimi.com":
			executor, okExecutor = m.executors["kimi"]
		}
	}
	if !okExecutor || executor == nil {
		return nil, false
	}
	return executor, true
}

// Executor returns the registered provider executor for a provider key.
func (m *Manager) Executor(provider string) (ProviderExecutor, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.executorLocked(provider)
}

// CloseExecutionSession asks all registered executors to release the supplied execution session.
func (m *Manager) CloseExecutionSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || sessionID == "" {
		return
	}

	m.mu.Lock()
	if sessionID == CloseAllExecutionSessionsID {
		m.clearHomeRuntimeAuthsLocked()
	} else {
		m.clearHomeRuntimeAuthsForSessionLocked(sessionID)
	}
	executors := make([]ProviderExecutor, 0, len(m.executors))
	for _, exec := range m.executors {
		executors = append(executors, exec)
	}
	m.mu.Unlock()

	for i := range executors {
		if closer, ok := executors[i].(ExecutionSessionCloser); ok && closer != nil {
			closer.CloseExecutionSession(sessionID)
		}
	}
}
