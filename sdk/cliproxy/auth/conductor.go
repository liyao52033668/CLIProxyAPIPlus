// Package auth provides authentication management, scheduling, and session handling for CLIProxyAPI.
package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// ProviderExecutor defines the contract required by Manager to execute provider calls.
type ProviderExecutor interface {
	// Identifier returns the provider key handled by this executor.
	Identifier() string
	// Execute handles non-streaming execution and returns the provider response payload.
	Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	// ExecuteStream handles streaming execution and returns a StreamResult containing
	// upstream headers and a channel of provider chunks.
	ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
	// Refresh attempts to refresh provider credentials and returns the updated auth state.
	Refresh(ctx context.Context, auth *Auth) (*Auth, error)
	// CountTokens returns the token count for the given request.
	CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	// HttpRequest injects provider credentials into the supplied HTTP request and executes it.
	// Callers must close the response body when non-nil.
	HttpRequest(ctx context.Context, auth *Auth, req *http.Request) (*http.Response, error)
}

// AuthProber performs a read-only upstream credential check.
type AuthProber interface {
	ProbeAuth(ctx context.Context, auth *Auth) error
}

// AuthModelProber is an optional extension of AuthProber for executors whose
// credential check depends on a caller-supplied model name.
type AuthModelProber interface {
	ProbeAuthWithModel(ctx context.Context, auth *Auth, model string) error
}

// ExecutionSessionCloser allows executors to release per-session runtime resources.
type ExecutionSessionCloser interface {
	CloseExecutionSession(sessionID string)
}

// ExecutionSessionSharer reports whether a replaced executor shares its execution
// session store with the replacement executor so active sessions stay open.
type ExecutionSessionSharer interface {
	SharesExecutionSessionsWith(other ProviderExecutor) bool
}

// AuthExecutionSessionCloser allows executors to release execution sessions
// associated with a removed credential without tearing down other credentials' sessions.
type AuthExecutionSessionCloser interface {
	CloseAuthExecutionSessions(authID string)
}

const (
	homeAuthCountMetadataKey = "__cliproxy_home_auth_count"
	// CloseAllExecutionSessionsID asks an executor to release all active execution sessions.
	// Executors that do not support this marker may ignore it.
	CloseAllExecutionSessionsID = "__all_execution_sessions__"
)

// RefreshEvaluator allows runtime state to override refresh decisions.
type RefreshEvaluator interface {
	ShouldRefresh(now time.Time, auth *Auth) bool
}

const (
	refreshCheckInterval  = 5 * time.Second
	refreshMaxConcurrency = 16
	refreshPendingBackoff = time.Minute
	refreshFailureBackoff = 1 * time.Minute
	// invalidGrantBackoffBase/invalidGrantBackoffMax bound the exponential retry
	// backoff applied when an enabled credential fails to refresh with invalid_grant,
	// leaving room for CAPTCHA/checkpoint recovery before giving up.
	invalidGrantBackoffBase = time.Minute
	invalidGrantBackoffMax  = 30 * time.Minute
	// refreshIneffectiveBackoff throttles refresh attempts when an executor returns
	// success but the auth still evaluates as needing refresh (e.g. token expiry
	// wasn't updated). Without this guard, the auto-refresh loop can tight-loop and
	// burn CPU at idle.
	refreshIneffectiveBackoff = 30 * time.Second
	quotaBackoffBase          = time.Second
	quotaBackoffMax           = 30 * time.Minute
	// minQuotaCooldownFloor enforces a minimum wait when an upstream Retry-After
	// hint is zero or sub-second, preventing 429 retry thrash against credentials.
	minQuotaCooldownFloor        = 10 * time.Second
	autoModelFailoverMaxAttempts = 3
	// transientErrorCooldown is the legacy default cooldown for transient
	// upstream errors (408/500/502/503/504/520-526).
	transientErrorCooldown = time.Minute
)

var quotaCooldownDisabled atomic.Bool

// SetQuotaCooldownDisabled toggles quota cooldown scheduling globally.
func SetQuotaCooldownDisabled(disable bool) {
	quotaCooldownDisabled.Store(disable)
}

func quotaCooldownDisabledForAuth(auth *Auth) bool {
	if auth != nil {
		if override, ok := auth.DisableCoolingOverride(); ok {
			return override
		}
	}
	return quotaCooldownDisabled.Load()
}

// Result captures execution outcome used to adjust auth state.
type Result struct {
	// AuthID references the auth that produced this result.
	AuthID string
	// Provider is copied for convenience when emitting hooks.
	Provider string
	// Model is the upstream model identifier used for the request.
	Model string
	// Success marks whether the execution succeeded.
	Success bool
	// RetryAfter carries a provider supplied retry hint (e.g. 429 retryDelay).
	RetryAfter *time.Duration
	// CredentialScope indicates that the failure affects the whole credential across models (e.g. Anthropic 5h/7d unified limits).
	CredentialScope bool
	// Error describes the failure when Success is false.
	Error *Error
	// IsAuto indicates this was an auto-resolved model (from "auto" model selection).
	IsAuto bool
	// SkipQuotaObservation reports that this result must not replace the last
	// observed watermark. Count-tokens requests reuse the credential but are not
	// generation traffic; their response headers are not a generation snapshot.
	SkipQuotaObservation bool
	// ExecutionSeq is the manager-local monotonic sequence assigned when the
	// execution was dispatched upstream. It orders in-flight executions so a
	// success dispatched before a cooldown was recorded cannot clear that
	// cooldown. Zero means unknown (direct MarkResult callers) and is exempt
	// from the ordering guard.
	ExecutionSeq uint64
}

// isCredentialScopedError reports whether the execution error explicitly
// marks itself as affecting the whole credential (issue #6690).
func isCredentialScopedError(err error) bool {
	if err == nil {
		return false
	}
	type credentialScopedProvider interface {
		IsCredentialScoped() bool
	}
	var csp credentialScopedProvider
	return errors.As(err, &csp) && csp != nil && csp.IsCredentialScoped()
}

func newErrorFromExecution(err error) *Error {
	if err == nil {
		return nil
	}
	e := &Error{}
	if authErr, ok := errors.AsType[*Error](err); ok && authErr != nil {
		e.Code = authErr.Code
		e.Message = authErr.Message
		e.Retryable = authErr.Retryable
		e.HTTPStatus = authErr.HTTPStatus
	} else {
		e.Message = err.Error()
		if se, ok := errors.AsType[cliproxyexecutor.StatusError](err); ok && se != nil {
			e.HTTPStatus = se.StatusCode()
		}
	}
	if e.Message == "" {
		e.Message = "unknown error"
	}
	if isTOSViolationError(err) {
		// A terms-of-service rejection is terminal for the credential: it must be
		// deactivated rather than cooled down, because the token keeps working
		// while inference stays refused.
		e.Code = tosViolationErrorCode
		e.Retryable = false
		return e
	}
	if isRequestScopedError(err) || isRequestInvalidError(err) {
		e.Code = requestScopedErrorCode
	} else if isTransientTransportExecutionError(err) {
		// The credential is healthy but this attempt produced no usable output.
		// Rotation and cross-provider failover stay enabled; only the cooldown
		// is suppressed.
		e.Code = transientTransportErrorCode
	}
	return e
}

// transientTransportErrorCode marks an attempt the selected credential did not
// cause (for example a Gemini-family HTTP 200 with no generated output).
const transientTransportErrorCode = "transient_transport"

// isTransientTransportExecutionError reports whether err explicitly opts out of
// credential cooldown without stopping credential rotation.
func isTransientTransportExecutionError(err error) bool {
	if err == nil {
		return false
	}
	type transientTransportProvider interface {
		IsTransientTransport() bool
	}
	var provider transientTransportProvider
	if errors.As(err, &provider) && provider != nil {
		return provider.IsTransientTransport()
	}
	return false
}

// isTransientTransportResultError reports whether a classified result error
// carries the transient-transport code.
func isTransientTransportResultError(err *Error) bool {
	return err != nil && err.Code == transientTransportErrorCode
}

// tosViolationErrorCode marks a credential deactivated by a provider
// terms-of-service rejection.
const tosViolationErrorCode = "tos_violation"

// isTOSViolationError reports whether the execution error marks the credential as
// rejected for a terms-of-service violation.
func isTOSViolationError(err error) bool {
	if err == nil {
		return false
	}
	type tosViolationProvider interface {
		IsTOSViolation() bool
	}
	var tvp tosViolationProvider
	return errors.As(err, &tvp) && tvp != nil && tvp.IsTOSViolation()
}

// Selector chooses an auth candidate for execution.
type Selector interface {
	Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error)
}

// StoppableSelector is an optional interface for selectors that hold resources.
// Selectors that implement this interface will have Stop called during shutdown.
type StoppableSelector interface {
	Selector
	Stop()
}

// Hook captures lifecycle callbacks for observing auth changes.
type Hook interface {
	// OnAuthRegistered fires when a new auth is registered.
	OnAuthRegistered(ctx context.Context, auth *Auth)
	// OnAuthUpdated fires when an existing auth changes state.
	OnAuthUpdated(ctx context.Context, auth *Auth)
	// OnResult fires when execution result is recorded.
	OnResult(ctx context.Context, result Result)
}

// NoopHook provides optional hook defaults.
type NoopHook struct{}

// OnAuthRegistered implements Hook.
func (NoopHook) OnAuthRegistered(context.Context, *Auth) {}

// OnAuthUpdated implements Hook.
func (NoopHook) OnAuthUpdated(context.Context, *Auth) {}

// OnResult implements Hook.
func (NoopHook) OnResult(context.Context, Result) {}

type homeAuthDispatcher interface {
	HeartbeatOK() bool
	RPopAuth(ctx context.Context, model string, sessionID string, headers http.Header, count int) ([]byte, error)
}

var currentHomeDispatcher = func() homeAuthDispatcher {
	return home.Current()
}

// Manager orchestrates auth lifecycle, selection, execution, and persistence.
type Manager struct {
	inFlightTracker *inFlightTracker
	store           Store
	executors       map[string]ProviderExecutor
	selector        Selector
	hook            Hook
	mu              sync.RWMutex
	auths           map[string]*Auth
	scheduler       *authScheduler
	// syncSchedulerMu serializes scheduler sync checks so concurrent pick retries
	// do not rebuild the scheduler redundantly.
	syncSchedulerMu sync.Mutex
	// structuralEpoch increments on every structural auth change (register, update,
	// remove, load) so scheduler syncs can detect fresh modifications.
	structuralEpoch atomic.Uint64
	// executionSeq stamps upstream dispatches with a monotonic sequence used
	// to reject cooldown clears from executions dispatched before the cooldown.
	executionSeq atomic.Uint64
	// syncedVersion records the version (structural + registry epoch) the scheduler
	// last observed, allowing syncScheduler to skip redundant rebuilds.
	syncedVersion atomic.Uint64
	// homeRuntimeAuths caches auths returned by Home so websocket sessions can
	// reuse an established upstream credential without dispatching every turn.
	homeRuntimeAuths map[string]map[string]*Auth
	// providerOffsets tracks per-model provider rotation state for multi-provider routing.
	providerOffsets map[string]int

	// Retry controls request retry behavior.
	requestRetry        atomic.Int32
	maxRetryCredentials atomic.Int32
	maxRetryInterval    atomic.Int64
	// maxRetryCredentialsPerProvider caps how many API-key credentials of one
	// provider group a single request may attempt. Zero (default) keeps the
	// previous behaviour where only the global credential limit applies.
	maxRetryCredentialsPerProvider atomic.Int32

	// oauthModelAlias stores global OAuth model alias mappings (alias -> upstream name) keyed by channel.
	oauthModelAlias atomic.Value

	// apiKeyModelAlias caches resolved model alias mappings for API-key auths.
	// Keyed by auth.ID, value is alias(lower) -> upstream model (including suffix).
	apiKeyModelAlias atomic.Value

	// modelPoolOffsets tracks per-auth alias pool rotation state.
	modelPoolOffsets map[string]int

	// runtimeConfig stores the latest application config for request-time decisions.
	// It is initialized in NewManager; never Load() before first Store().
	runtimeConfig atomic.Value

	// Optional HTTP RoundTripper provider injected by host.
	rtProvider RoundTripperProvider

	// Auto refresh state
	refreshCancel context.CancelFunc
	refreshLoop   *authAutoRefreshLoop

	// persistLocks serializes disk persistence per auth ID and guards against out-of-order writes.
	persistLocks sync.Map
}

type updateAuthMode int

const (
	updateModeReplace updateAuthMode = iota
	updateModeRefresh
	updateModePrepare
)

// authPersistLock serializes disk persistence per auth ID and guards against out-of-order writes.
type authPersistLock struct {
	mu              sync.Mutex
	lastPersistedAt time.Time
}

// NewManager constructs a manager with optional custom selector and hook.
func NewManager(store Store, selector Selector, hook Hook) *Manager {
	if selector == nil {
		selector = &RoundRobinSelector{}
	}
	if hook == nil {
		hook = NoopHook{}
	}
	manager := &Manager{
		inFlightTracker:  newInFlightTracker(),
		store:            store,
		executors:        make(map[string]ProviderExecutor),
		selector:         selector,
		hook:             hook,
		auths:            make(map[string]*Auth),
		homeRuntimeAuths: make(map[string]map[string]*Auth),
		providerOffsets:  make(map[string]int),
		modelPoolOffsets: make(map[string]int),
	}
	// atomic.Value requires non-nil initial value.
	manager.runtimeConfig.Store(&internalconfig.Config{})
	manager.apiKeyModelAlias.Store(apiKeyModelAliasTable(nil))
	manager.scheduler = newAuthScheduler(selector)
	return manager
}

func isBuiltInSelector(selector Selector) bool {
	switch selector.(type) {
	case *RoundRobinSelector, *FillFirstSelector:
		return true
	default:
		return false
	}
}

func (m *Manager) syncSchedulerFromSnapshot(auths []*Auth) {
	if m == nil || m.scheduler == nil {
		return
	}
	m.scheduler.rebuild(auths)
}

func (m *Manager) syncScheduler() {
	if m == nil || m.scheduler == nil {
		return
	}
	currentVer := m.currentVersion()
	if currentVer == m.syncedVersion.Load() {
		return
	}
	m.checkAndSyncScheduler()
}

func (m *Manager) snapshotAuths() []*Auth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Auth, 0, len(m.auths))
	for _, a := range m.auths {
		out = append(out, a.Clone())
	}
	return out
}

// RefreshSchedulerEntry re-upserts a single auth into the scheduler so that its
// supportedModelSet is rebuilt from the current global model registry state.
// This must be called after models have been registered for a newly added auth,
// because the initial scheduler.upsertAuth during Register/Update runs before
// registerModelsForAuth and therefore snapshots an empty model set.
func (m *Manager) RefreshSchedulerEntry(authID string) {
	if m == nil || m.scheduler == nil || authID == "" {
		return
	}
	m.mu.RLock()
	auth, ok := m.auths[authID]
	if !ok || auth == nil {
		m.mu.RUnlock()
		return
	}
	snapshot := auth.Clone()
	m.mu.RUnlock()
	m.structuralEpoch.Add(1)
	m.scheduler.upsertAuth(snapshot)
}

// ReconcileRegistryModelStates aligns per-model runtime state with the current
// registry snapshot for one auth.
//
// Supported models are reset to a clean state because re-registration already
// cleared the registry-side cooldown/suspension snapshot. ModelStates for
// models that are no longer present in the registry are pruned entirely so
// renamed/removed models cannot keep auth-level status stale.
func (m *Manager) ReconcileRegistryModelStates(ctx context.Context, authID string) {
	if m == nil || authID == "" {
		return
	}

	supportedModels := registry.GetGlobalRegistry().GetModelsForClient(authID)
	supported := make(map[string]struct{}, len(supportedModels))
	for _, model := range supportedModels {
		if model == nil {
			continue
		}
		modelKey := canonicalModelKey(model.ID)
		if modelKey == "" {
			continue
		}
		supported[modelKey] = struct{}{}
	}

	var snapshot *Auth
	now := time.Now()

	m.mu.Lock()
	auth, ok := m.auths[authID]
	if ok && auth != nil && len(auth.ModelStates) > 0 {
		changed := false
		for modelKey, state := range auth.ModelStates {
			baseModel := canonicalModelKey(modelKey)
			if baseModel == "" {
				baseModel = strings.TrimSpace(modelKey)
			}
			if _, supportedModel := supported[baseModel]; !supportedModel {
				// Drop state for models that disappeared from the current registry
				// snapshot. Keeping them around leaks stale errors into auth-level
				// status, management output, and websocket fallback checks.
				delete(auth.ModelStates, modelKey)
				changed = true
				continue
			}
			if state == nil {
				continue
			}
			if modelStateIsClean(state) {
				continue
			}
			resetModelState(state, now)
			changed = true
		}
		if len(auth.ModelStates) == 0 {
			auth.ModelStates = nil
		}
		if changed {
			updateAggregatedAvailability(auth, now)
			if !hasModelError(auth, now) {
				auth.LastError = nil
				auth.StatusMessage = ""
				auth.Status = StatusActive
			}
			auth.UpdatedAt = now
			if errPersist := m.persist(ctx, auth); errPersist != nil {
				logEntryWithRequestID(ctx).WithField("auth_id", auth.ID).Warnf("failed to persist auth changes during model state reconciliation: %v", errPersist)
			}
			snapshot = auth.Clone()
		}
	}
	m.mu.Unlock()

	if m.scheduler != nil && snapshot != nil {
		m.scheduler.upsertAuth(snapshot)
	}
}

func (m *Manager) SetSelector(selector Selector) {
	if m == nil {
		return
	}
	if selector == nil {
		selector = &RoundRobinSelector{}
	}
	m.mu.Lock()
	m.selector = selector
	m.mu.Unlock()
	if m.scheduler != nil {
		m.scheduler.setSelector(selector)
		m.structuralEpoch.Add(1)
		m.syncScheduler()
	}
}

// SetStore swaps the underlying persistence store.
func (m *Manager) SetStore(store Store) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store = store
}

// SetRoundTripperProvider register a provider that returns a per-auth RoundTripper.
func (m *Manager) SetRoundTripperProvider(p RoundTripperProvider) {
	m.mu.Lock()
	m.rtProvider = p
	m.mu.Unlock()
}

// SetConfig updates the runtime config snapshot used by request-time helpers.
// Callers should provide the latest config on reload so per-credential alias mapping stays in sync.
func (m *Manager) SetConfig(cfg *internalconfig.Config) {
	if m == nil {
		return
	}
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	m.runtimeConfig.Store(cfg)
	if !cfg.Home.Enabled {
		m.clearHomeRuntimeAuths()
	}
	transientErrorCooldownSeconds.Store(int64(cfg.TransientErrorCooldownSeconds))
	m.rebuildAPIKeyModelAliasFromRuntimeConfig()
}

// HomeEnabled reports whether the home control plane integration is enabled in the runtime config.
func (m *Manager) HomeEnabled() bool {
	if m == nil {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return cfg != nil && cfg.Home.Enabled
}
