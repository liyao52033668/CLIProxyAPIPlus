// Package registry provides centralized model management for all AI service providers.
// It implements a dynamic model registry with reference counting to track active clients
// and automatically hide models when no clients are available or when quota is exceeded.
package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	misc "github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
	log "github.com/sirupsen/logrus"
)

// OpenAIImageModelType marks models that are callable through OpenAI-compatible image endpoints.
const OpenAIImageModelType = "openai-image"

// NativeCapabilities contains tri-state native capability metadata from the catalog.
type NativeCapabilities struct {
	// WebSearch reports explicit per-model support for native web search.
	// nil means the catalog has not established support either way.
	WebSearch *bool `json:"web_search,omitempty"`
}

// ModelInfo represents information about an available model
type ModelInfo struct {
	// ID is the unique identifier for the model
	ID string `json:"id"`
	// MetadataModelID identifies the canonical model used to resolve client metadata.
	// It is internal and must not be exposed in model-list responses.
	MetadataModelID string `json:"-"`
	// ExplicitThinking indicates thinking/reasoning configuration was explicitly configured for this model.
	ExplicitThinking bool `json:"-"`
	// ExplicitInputModalities indicates input modalities were explicitly configured for this model.
	ExplicitInputModalities bool `json:"-"`
	// Object type for the model (typically "model")
	Object string `json:"object"`
	// Created timestamp when the model was created
	Created int64 `json:"created"`
	// OwnedBy indicates the organization that owns the model
	OwnedBy string `json:"owned_by"`
	// Type indicates the model type (e.g., "claude", "gemini", "openai")
	Type string `json:"type"`
	// DisplayName is the human-readable name for the model
	DisplayName string `json:"display_name,omitempty"`
	// Name is used for Gemini-style model names
	Name string `json:"name,omitempty"`
	// Version is the model version
	Version string `json:"version,omitempty"`
	// Description provides detailed information about the model
	Description string `json:"description,omitempty"`
	// InputTokenLimit is the maximum input token limit
	InputTokenLimit int `json:"inputTokenLimit,omitempty"`
	// OutputTokenLimit is the maximum output token limit
	OutputTokenLimit int `json:"outputTokenLimit,omitempty"`
	// SupportedGenerationMethods lists supported generation methods
	SupportedGenerationMethods []string `json:"supportedGenerationMethods,omitempty"`
	// ContextLength is the context window size
	ContextLength int `json:"context_length,omitempty"`
	// MaxContextLength is an explicit per-model context window override from configuration.
	// It is carried internally for Codex client model catalog generation.
	MaxContextLength int `json:"-"`
	// MaxCompletionTokens is the maximum completion tokens
	MaxCompletionTokens int `json:"max_completion_tokens,omitempty"`
	// SupportedParameters lists supported parameters
	SupportedParameters []string `json:"supported_parameters,omitempty"`
	// SupportedEndpoints lists supported API endpoints (e.g., "/chat/completions", "/responses").
	SupportedEndpoints []string `json:"supported_endpoints,omitempty"`
	// SupportedInputModalities lists supported input modalities (e.g., TEXT, IMAGE, VIDEO, AUDIO)
	SupportedInputModalities []string `json:"supportedInputModalities,omitempty"`
	// SupportedOutputModalities lists supported output modalities (e.g., TEXT, IMAGE)
	SupportedOutputModalities []string `json:"supportedOutputModalities,omitempty"`

	// SupportsWebSearch indicates this Antigravity model is listed by
	// fetchAvailableModels.webSearchModelIds and can execute native googleSearch.
	SupportsWebSearch bool `json:"supports_web_search,omitempty"`

	// NativeCapabilities contains internal, static per-model capability metadata.
	// It is intentionally separate from Antigravity's dynamically probed capability.
	NativeCapabilities *NativeCapabilities `json:"-"`

	// Thinking holds provider-specific reasoning/thinking budget capabilities.
	// This is optional and currently used for Gemini thinking budget normalization.
	Thinking *ThinkingSupport `json:"thinking,omitempty"`

	// Config holds model-specific runtime overrides loaded from models.json.
	Config *ModelConfig `json:"config,omitempty"`

	// UserDefined indicates this model was defined through config file's models[]
	// array (e.g., openai-compatibility.*.models[], *-api-key.models[]).
	// UserDefined models have thinking configuration passed through without validation.
	UserDefined bool `json:"-"`

	// PriceFactor is the provider's credit multiplier for this model when the
	// upstream publishes one (Qoder does). A value of exactly 0 means the model
	// is free to call, which is stricter than a "has free entitlement" flag: an
	// entitlement model can still bill at a non-zero multiplier. Nil means the
	// provider did not report a multiplier, so nothing can be concluded.
	PriceFactor *float64 `json:"-"`
	// IsFree reports the provider's "includes free entitlement" flag. It is
	// weaker than PriceFactor == 0 and must not be used alone to decide a model
	// is free of charge.
	IsFree bool `json:"-"`

	// QoderEnabled reflects the catalog's enable flag when the provider reports one.
	QoderEnabled *bool `json:"-"`
	// DisabledReason is the provider's reason text for a disabled model.
	DisabledReason string `json:"-"`
	// ContextWindows lists optional context window sizes published by the provider.
	ContextWindows []int `json:"-"`
	// ContextWindowLabels holds the matching labels for ContextWindows.
	ContextWindowLabels []string `json:"-"`
	// ContextWindowDefault is the default context window label.
	ContextWindowDefault string `json:"-"`
	// ReasoningEfforts lists the provider's supported reasoning effort levels.
	ReasoningEfforts []string `json:"-"`
	// ReasoningDefaultEffort is the provider's default reasoning effort level.
	ReasoningDefaultEffort string `json:"-"`
	// ReasoningCanDisable reports whether thinking can be explicitly disabled.
	ReasoningCanDisable bool `json:"-"`
	// PriceFactorPeak is the peak-time credit multiplier when published.
	PriceFactorPeak *float64 `json:"-"`
	// PriceFactorValley is the off-peak credit multiplier when published.
	PriceFactorValley *float64 `json:"-"`
	// OffPeakActive reports the provider's active promotion flag.
	OffPeakActive bool `json:"-"`
	// OffPeakWindowStart, OffPeakWindowEnd, OffPeakTimezone describe the off-peak window.
	OffPeakWindowStart string `json:"-"`
	OffPeakWindowEnd   string `json:"-"`
	OffPeakTimezone    string `json:"-"`
	// OffPeakDescription is the human-readable promotion description.
	OffPeakDescription string `json:"-"`
	// SupportsVision reports whether the model accepts image input.
	SupportsVision bool `json:"-"`
	// SupportsToolCalls reports whether the model supports tool calling.
	SupportsToolCalls bool `json:"-"`
}

// ModelConfig holds optional runtime overrides for a model definition.
type ModelConfig struct {
	// OverrideHeader forces upstream request headers when non-empty.
	// Keys are header names (e.g. "user-agent"); values replace any existing header.
	OverrideHeader map[string]string `json:"override_header,omitempty"`
}

// UnmarshalJSON loads internal native capability metadata without exposing it
// through ModelInfo's normal JSON serialization.
func (m *ModelInfo) UnmarshalJSON(data []byte) error {
	type modelInfoAlias ModelInfo
	aux := struct {
		*modelInfoAlias
		NativeCapabilities *NativeCapabilities `json:"native_capabilities"`
	}{modelInfoAlias: (*modelInfoAlias)(m)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	m.NativeCapabilities = aux.NativeCapabilities
	return nil
}

type availableModelsCacheEntry struct {
	models    []map[string]any
	expiresAt time.Time
}

// ThinkingSupport describes a model family's supported internal reasoning budget range.
// Values are interpreted in provider-native token units.
type ThinkingSupport struct {
	// Min is the minimum allowed thinking budget (inclusive).
	Min int `json:"min,omitempty" yaml:"min,omitempty"`
	// Max is the maximum allowed thinking budget (inclusive).
	Max int `json:"max,omitempty" yaml:"max,omitempty"`
	// ZeroAllowed indicates whether 0 is a valid value (to disable thinking).
	ZeroAllowed bool `json:"zero_allowed,omitempty" yaml:"zero-allowed,omitempty"`
	// DynamicAllowed indicates whether -1 is a valid value (dynamic thinking budget).
	DynamicAllowed bool `json:"dynamic_allowed,omitempty" yaml:"dynamic-allowed,omitempty"`
	// DisableType is the Claude thinking.type sent when thinking is turned off.
	// Empty means "disabled"; claude-sonnet-5-5 needs "between_tools".
	DisableType string `json:"disable_type,omitempty" yaml:"disable-type,omitempty"`
	// Levels defines discrete reasoning effort levels (e.g., "low", "medium", "high").
	// When set, the model uses level-based reasoning instead of token budgets.
	Levels []string `json:"levels,omitempty" yaml:"levels,omitempty"`
	// Modes declares client work modes (e.g. "persistent", "ultra"), not ordered
	// reasoning effort levels.
	Modes []string `json:"modes,omitempty" yaml:"modes,omitempty"`
}

// ModelRegistration tracks a model's availability
type ModelRegistration struct {
	// Info contains the model metadata
	Info *ModelInfo
	// InfoByProvider maps provider identifiers to specific ModelInfo to support differing capabilities.
	InfoByProvider map[string]*ModelInfo
	// Count is the number of active clients that can provide this model
	Count int
	// LastUpdated tracks when this registration was last modified
	LastUpdated time.Time
	// QuotaExceededClients tracks which clients have exceeded quota for this model
	QuotaExceededClients map[string]*time.Time
	// Providers tracks available clients grouped by provider identifier
	Providers map[string]int
	// SuspendedClients tracks temporarily disabled clients keyed by client ID
	SuspendedClients map[string]string
	// SuspendedClientDeadlines records optional expiry deadlines for suspended
	// clients. Clients without an entry (or with a zero deadline) stay suspended
	// until explicitly resumed.
	SuspendedClientDeadlines map[string]time.Time
	// SelectionCount tracks how many times this model has been selected
	SelectionCount int64
	// LastSelectedAt is the last time this model was chosen by auto selection.
	LastSelectedAt time.Time
	// RegistrationOrder preserves deterministic model ordering based on first registration.
	RegistrationOrder uint64
}

// ModelRegistryHook provides optional callbacks for external integrations to track model list changes.
// Hook implementations must be non-blocking and resilient; calls are executed asynchronously and panics are recovered.
type ModelRegistryHook interface {
	OnModelsRegistered(ctx context.Context, provider, clientID string, models []*ModelInfo)
	OnModelsUnregistered(ctx context.Context, provider, clientID string)
}

// ModelRegistry manages the global registry of available models
type ModelRegistry struct {
	// models maps model ID to registration information
	models map[string]*ModelRegistration
	// clientModels maps client ID to the models it provides
	clientModels map[string][]string
	// clientModelInfos maps client ID to a map of model ID -> ModelInfo
	// This preserves the original model info provided by each client
	clientModelInfos map[string]map[string]*ModelInfo
	// clientProviders maps client ID to its provider identifier
	clientProviders map[string]string
	// mutex ensures thread-safe access to the registry
	mutex *sync.RWMutex
	// availableModelsCache stores per-handler snapshots for GetAvailableModels.
	availableModelsCache map[string]availableModelsCacheEntry
	// hook is an optional callback sink for model registration changes
	hook ModelRegistryHook
	// roundRobinIndex tracks the last selected model index for round-robin selection
	roundRobinIndex int
	// stickyState tracks per-handler-type sticky session state
	stickyState map[string]*stickySessionState
	// disabledAutoModels tracks temporarily disabled auto-resolved models.
	// Format: "modelID:authID". Managed via config.yaml and Management API.
	disabledAutoModels map[string]struct{}
	// disabledPersistFunc is called to persist disabled auto models to config.
	// If nil, no persistence is performed.
	disabledPersistFunc func(models []string)
	// highestPriorityFunc reports the highest currently available auth priority for a model.
	highestPriorityFunc func(handlerType, modelID string) (int, bool)
	// nextRegistrationOrder assigns deterministic ordering to newly seen models.
	nextRegistrationOrder uint64
	// registrationEpoch tracks monotonic client registration and deregistration structural changes.
	registrationEpoch atomic.Uint64
}

// RegistrationEpoch returns a monotonically increasing epoch that increments whenever
// client model registrations or deregistrations occur.
func (r *ModelRegistry) RegistrationEpoch() uint64 {
	if r == nil {
		return 0
	}
	return r.registrationEpoch.Load()
}

// stickySessionState tracks the sticky model for a handler type
type stickySessionState struct {
	ModelID      string // Current sticky model ID
	IsAuto       bool   // Whether this was an auto resolution
	Success      bool   // Whether the model is currently succeeding
	SelectionIdx int    // Round-robin selection index when this sticky started
}

// Global model registry instance
var globalRegistry *ModelRegistry
var registryOnce sync.Once

// GetGlobalRegistry returns the global model registry instance
func GetGlobalRegistry() *ModelRegistry {
	registryOnce.Do(func() {
		globalRegistry = &ModelRegistry{
			models:               make(map[string]*ModelRegistration),
			clientModels:         make(map[string][]string),
			clientModelInfos:     make(map[string]map[string]*ModelInfo),
			clientProviders:      make(map[string]string),
			availableModelsCache: make(map[string]availableModelsCacheEntry),
			mutex:                &sync.RWMutex{},
			disabledAutoModels:   make(map[string]struct{}),
		}
	})
	return globalRegistry
}
func (r *ModelRegistry) ensureAvailableModelsCacheLocked() {
	if r.availableModelsCache == nil {
		r.availableModelsCache = make(map[string]availableModelsCacheEntry)
	}
}

func (r *ModelRegistry) invalidateAvailableModelsCacheLocked() {
	if len(r.availableModelsCache) == 0 {
		return
	}
	clear(r.availableModelsCache)
}

// LookupModelInfo searches dynamic registry (provider-specific > global) then static definitions.
func LookupModelInfo(modelID string, provider ...string) *ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}

	p := ""
	if len(provider) > 0 {
		p = strings.ToLower(strings.TrimSpace(provider[0]))
	}

	if info := GetGlobalRegistry().GetModelInfo(modelID, p); info != nil {
		return cloneModelInfo(info)
	}
	if p != "" {
		// Prefer the channel's own static catalog before the global list so a
		// model registered under several providers keeps provider-specific caps.
		if info := LookupStaticModelInfoByChannel(modelID, p); info != nil {
			return cloneModelInfo(info)
		}
	}
	return cloneModelInfo(LookupStaticModelInfo(modelID))
}

// NativeCapabilityRoute describes one registered route to a public model.
type NativeCapabilityRoute struct {
	Provider           string
	NativeCapabilities *NativeCapabilities
}

// ResolveResponsesWebSearchCapability conservatively resolves native web search
// across every route that can serve a public model. A known unsupported route or
// explicit model-level false wins; missing/unknown data produces unknown.
func ResolveResponsesWebSearchCapability(routes []NativeCapabilityRoute) *bool {
	if len(routes) == 0 {
		return nil
	}

	hasUnknown := false
	for _, route := range routes {
		if route.NativeCapabilities != nil && route.NativeCapabilities.WebSearch != nil && !*route.NativeCapabilities.WebSearch {
			return boolPointer(false)
		}
		pathSupport := responsesWebSearchProviderPathSupport(route.Provider)
		if pathSupport == nil {
			hasUnknown = true
			continue
		}
		if !*pathSupport {
			return boolPointer(false)
		}
		if route.NativeCapabilities == nil || route.NativeCapabilities.WebSearch == nil {
			hasUnknown = true
		}
	}
	if hasUnknown {
		return nil
	}
	return boolPointer(true)
}

func responsesWebSearchProviderPathSupport(provider string) *bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch provider {
	case "codex", "xai", "claude", "antigravity":
		return boolPointer(true)
	case "openai", "openai-compatibility", "gemini", "aistudio", "vertex", "kimi", "kimi-ai", "kimi.ai", "kimi.com", "interactions", "gemini-interactions":
		return boolPointer(false)
	default:
		if strings.HasPrefix(provider, "openai-compatible-") {
			return boolPointer(false)
		}
		return nil
	}
}

func boolPointer(value bool) *bool {
	return &value
}

// GetResponsesWebSearchCapability resolves capability metadata across every
// registered client route for the exact public model ID.
func (r *ModelRegistry) GetResponsesWebSearchCapability(modelID string) *bool {
	modelID = strings.TrimSpace(modelID)
	if r == nil || modelID == "" {
		return nil
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	routes := make([]NativeCapabilityRoute, 0)
	for clientID, modelIDs := range r.clientModels {
		for _, registeredID := range modelIDs {
			if strings.TrimSpace(registeredID) != modelID {
				continue
			}
			var nativeCapabilities *NativeCapabilities
			if info := r.clientModelInfos[clientID][registeredID]; info != nil {
				nativeCapabilities = info.NativeCapabilities
			}
			routes = append(routes, NativeCapabilityRoute{
				Provider:           r.clientProviders[clientID],
				NativeCapabilities: nativeCapabilities,
			})
		}
	}
	return ResolveResponsesWebSearchCapability(routes)
}

// ModelOverrideHeaders returns models.json config.override_header for the model, if any.
// The returned map is a defensive copy and may be empty but never nil when overrides exist.
func ModelOverrideHeaders(modelID string, provider ...string) map[string]string {
	info := LookupModelInfo(modelID, provider...)
	if info == nil || info.Config == nil || len(info.Config.OverrideHeader) == 0 {
		return nil
	}
	out := make(map[string]string, len(info.Config.OverrideHeader))
	for key, value := range info.Config.OverrideHeader {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SetHook sets an optional hook for observing model registration changes.
func (r *ModelRegistry) SetHook(hook ModelRegistryHook) {
	if r == nil {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.hook = hook
}

const defaultModelRegistryHookTimeout = 5 * time.Second
const modelQuotaExceededWindow = 5 * time.Minute

var modelRegistryHookTimeout = defaultModelRegistryHookTimeout

func SetModelRegistryHookTimeout(d time.Duration) {
	if d > 0 {
		modelRegistryHookTimeout = d
	}
}

func (r *ModelRegistry) triggerModelsRegistered(provider, clientID string, models []*ModelInfo) {
	hook := r.hook
	if hook == nil {
		return
	}
	modelsCopy := cloneModelInfosUnique(models)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("model registry hook OnModelsRegistered panic: %v", recovered)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), modelRegistryHookTimeout)
		defer cancel()
		hook.OnModelsRegistered(ctx, provider, clientID, modelsCopy)
	}()
}

func (r *ModelRegistry) triggerModelsUnregistered(provider, clientID string) {
	hook := r.hook
	if hook == nil {
		return
	}
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("model registry hook OnModelsUnregistered panic: %v", recovered)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), modelRegistryHookTimeout)
		defer cancel()
		hook.OnModelsUnregistered(ctx, provider, clientID)
	}()
}

// RegisterClient registers a client and its supported models
// Parameters:
//   - clientID: Unique identifier for the client
//   - clientProvider: Provider name (e.g., "gemini", "claude", "openai")
//   - models: List of models that this client can provide
func (r *ModelRegistry) RegisterClient(clientID, clientProvider string, models []*ModelInfo) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.ensureAvailableModelsCacheLocked()

	provider := strings.ToLower(clientProvider)
	uniqueModelIDs := make([]string, 0, len(models))
	rawModelIDs := make([]string, 0, len(models))
	newModels := make(map[string]*ModelInfo, len(models))
	newCounts := make(map[string]int, len(models))
	for _, model := range models {
		if model == nil || model.ID == "" {
			continue
		}
		rawModelIDs = append(rawModelIDs, model.ID)
		newCounts[model.ID]++
		if _, exists := newModels[model.ID]; exists {
			continue
		}
		newModels[model.ID] = model
		uniqueModelIDs = append(uniqueModelIDs, model.ID)
	}

	if len(uniqueModelIDs) == 0 {
		// No models supplied; unregister existing client state if present.
		r.unregisterClientInternal(clientID)
		delete(r.clientModels, clientID)
		delete(r.clientModelInfos, clientID)
		delete(r.clientProviders, clientID)
		r.invalidateAvailableModelsCacheLocked()
		misc.LogCredentialSeparator()
		return
	}

	// Structural change: bump the registration epoch before applying the update.
	r.registrationEpoch.Add(1)

	now := time.Now()

	oldModels, hadExisting := r.clientModels[clientID]
	oldProvider := r.clientProviders[clientID]
	providerChanged := oldProvider != provider
	if !hadExisting {
		// Pure addition path.
		for _, modelID := range rawModelIDs {
			model := newModels[modelID]
			r.addModelRegistration(modelID, provider, model, now)
		}
		r.clientModels[clientID] = append([]string(nil), rawModelIDs...)
		// Store client's own model infos
		clientInfos := make(map[string]*ModelInfo, len(newModels))
		for id, m := range newModels {
			clientInfos[id] = cloneModelInfo(m)
		}
		r.clientModelInfos[clientID] = clientInfos
		if provider != "" {
			r.clientProviders[clientID] = provider
		} else {
			delete(r.clientProviders, clientID)
		}
		r.invalidateAvailableModelsCacheLocked()
		r.triggerModelsRegistered(provider, clientID, models)
		log.Debugf("Registered client %s from provider %s with %d models", clientID, clientProvider, len(rawModelIDs))
		misc.LogCredentialSeparator()
		return
	}

	oldCounts := make(map[string]int, len(oldModels))
	for _, id := range oldModels {
		oldCounts[id]++
	}

	added := make([]string, 0)
	for _, id := range uniqueModelIDs {
		if oldCounts[id] == 0 {
			added = append(added, id)
		}
	}

	removed := make([]string, 0)
	for id := range oldCounts {
		if newCounts[id] == 0 {
			removed = append(removed, id)
		}
	}

	// Handle provider change for overlapping models before modifications.
	if providerChanged && oldProvider != "" {
		for id, newCount := range newCounts {
			if newCount == 0 {
				continue
			}
			oldCount := oldCounts[id]
			if oldCount == 0 {
				continue
			}
			toRemove := min(oldCount, newCount)
			if reg, ok := r.models[id]; ok && reg.Providers != nil {
				if count, okProv := reg.Providers[oldProvider]; okProv {
					if count <= toRemove {
						delete(reg.Providers, oldProvider)
						if reg.InfoByProvider != nil {
							delete(reg.InfoByProvider, oldProvider)
						}
					} else {
						reg.Providers[oldProvider] = count - toRemove
					}
				}
			}
		}
	}

	// Apply removals first to keep counters accurate.
	for _, id := range removed {
		oldCount := oldCounts[id]
		for range oldCount {
			r.removeModelRegistration(clientID, id, oldProvider, now)
		}
	}

	for id, oldCount := range oldCounts {
		newCount := newCounts[id]
		if newCount == 0 || oldCount <= newCount {
			continue
		}
		overage := oldCount - newCount
		for range overage {
			r.removeModelRegistration(clientID, id, oldProvider, now)
		}
	}

	// Apply additions.
	for id, newCount := range newCounts {
		oldCount := oldCounts[id]
		if newCount <= oldCount {
			continue
		}
		model := newModels[id]
		diff := newCount - oldCount
		for range diff {
			r.addModelRegistration(id, provider, model, now)
		}
	}

	// Update metadata for models that remain associated with the client.
	addedSet := make(map[string]struct{}, len(added))
	for _, id := range added {
		addedSet[id] = struct{}{}
	}
	for _, id := range uniqueModelIDs {
		model := newModels[id]
		if reg, ok := r.models[id]; ok {
			reg.Info = cloneModelInfo(model)
			if provider != "" {
				if reg.InfoByProvider == nil {
					reg.InfoByProvider = make(map[string]*ModelInfo)
				}
				reg.InfoByProvider[provider] = cloneModelInfo(model)
			}
			reg.LastUpdated = now
			// Re-registering an existing client/model binding starts a fresh registry
			// snapshot for that binding. Cooldown and suspension are transient
			// scheduling state and must not survive this reconciliation step.
			if reg.QuotaExceededClients != nil {
				delete(reg.QuotaExceededClients, clientID)
			}
			if reg.SuspendedClients != nil {
				delete(reg.SuspendedClients, clientID)
			}
			if providerChanged && provider != "" {
				if _, newlyAdded := addedSet[id]; newlyAdded {
					continue
				}
				overlapCount := newCounts[id]
				if oldCount := oldCounts[id]; oldCount < overlapCount {
					overlapCount = oldCount
				}
				if overlapCount <= 0 {
					continue
				}
				if reg.Providers == nil {
					reg.Providers = make(map[string]int)
				}
				reg.Providers[provider] += overlapCount
			}
		}
	}

	// Update client bookkeeping.
	if len(rawModelIDs) > 0 {
		r.clientModels[clientID] = append([]string(nil), rawModelIDs...)
	}
	// Update client's own model infos
	clientInfos := make(map[string]*ModelInfo, len(newModels))
	for id, m := range newModels {
		clientInfos[id] = cloneModelInfo(m)
	}
	r.clientModelInfos[clientID] = clientInfos
	if provider != "" {
		r.clientProviders[clientID] = provider
	} else {
		delete(r.clientProviders, clientID)
	}

	r.invalidateAvailableModelsCacheLocked()
	r.triggerModelsRegistered(provider, clientID, models)
	if len(added) == 0 && len(removed) == 0 && !providerChanged {
		// Only metadata (e.g., display name) changed; skip separator when no log output.
		return
	}

	log.Debugf("Reconciled client %s (provider %s) models: +%d, -%d", clientID, provider, len(added), len(removed))
	misc.LogCredentialSeparator()
}

func (r *ModelRegistry) addModelRegistration(modelID, provider string, model *ModelInfo, now time.Time) {
	if model == nil || modelID == "" {
		return
	}
	if existing, exists := r.models[modelID]; exists {
		existing.Count++
		existing.LastUpdated = now
		existing.Info = cloneModelInfo(model)
		if existing.SuspendedClients == nil {
			existing.SuspendedClients = make(map[string]string)
		}
		if existing.InfoByProvider == nil {
			existing.InfoByProvider = make(map[string]*ModelInfo)
		}
		if provider != "" {
			if existing.Providers == nil {
				existing.Providers = make(map[string]int)
			}
			existing.Providers[provider]++
			existing.InfoByProvider[provider] = cloneModelInfo(model)
		}
		log.Debugf("Incremented count for model %s, now %d clients", modelID, existing.Count)
		return
	}

	registration := &ModelRegistration{
		Info:                 cloneModelInfo(model),
		InfoByProvider:       make(map[string]*ModelInfo),
		Count:                1,
		LastUpdated:          now,
		QuotaExceededClients: make(map[string]*time.Time),
		SuspendedClients:     make(map[string]string),
		RegistrationOrder:    r.nextRegistrationOrder,
	}
	r.nextRegistrationOrder++
	if provider != "" {
		registration.Providers = map[string]int{provider: 1}
		registration.InfoByProvider[provider] = cloneModelInfo(model)
	}
	r.models[modelID] = registration
	log.Debugf("Registered new model %s from provider %s", modelID, provider)
}

func (r *ModelRegistry) removeModelRegistration(clientID, modelID, provider string, now time.Time) {
	registration, exists := r.models[modelID]
	if !exists {
		return
	}
	registration.Count--
	registration.LastUpdated = now
	if registration.QuotaExceededClients != nil {
		delete(registration.QuotaExceededClients, clientID)
	}
	if registration.SuspendedClients != nil {
		delete(registration.SuspendedClients, clientID)
		if registration.SuspendedClientDeadlines != nil {
			delete(registration.SuspendedClientDeadlines, clientID)
		}
	}
	if registration.Count < 0 {
		registration.Count = 0
	}
	if provider != "" && registration.Providers != nil {
		if count, ok := registration.Providers[provider]; ok {
			if count <= 1 {
				delete(registration.Providers, provider)
				if registration.InfoByProvider != nil {
					delete(registration.InfoByProvider, provider)
				}
			} else {
				registration.Providers[provider] = count - 1
			}
		}
	}
	log.Debugf("Decremented count for model %s, now %d clients", modelID, registration.Count)
	if registration.Count <= 0 {
		delete(r.models, modelID)
		log.Debugf("Removed model %s as no clients remain", modelID)
	}
}

// CloneModelInfo returns an independent copy suitable for provider catalogs.
func CloneModelInfo(model *ModelInfo) *ModelInfo { return cloneModelInfo(model) }

func cloneModelInfo(model *ModelInfo) *ModelInfo {
	if model == nil {
		return nil
	}
	copyModel := *model
	if len(model.SupportedGenerationMethods) > 0 {
		copyModel.SupportedGenerationMethods = append([]string(nil), model.SupportedGenerationMethods...)
	}
	if len(model.SupportedParameters) > 0 {
		copyModel.SupportedParameters = append([]string(nil), model.SupportedParameters...)
	}
	if len(model.SupportedEndpoints) > 0 {
		copyModel.SupportedEndpoints = append([]string(nil), model.SupportedEndpoints...)
	}
	if len(model.SupportedInputModalities) > 0 {
		copyModel.SupportedInputModalities = append([]string(nil), model.SupportedInputModalities...)
	}
	if len(model.SupportedOutputModalities) > 0 {
		copyModel.SupportedOutputModalities = append([]string(nil), model.SupportedOutputModalities...)
	}
	if model.NativeCapabilities != nil {
		copyCaps := *model.NativeCapabilities
		if model.NativeCapabilities.WebSearch != nil {
			webSearch := *model.NativeCapabilities.WebSearch
			copyCaps.WebSearch = &webSearch
		}
		copyModel.NativeCapabilities = &copyCaps
	}
	if model.Thinking != nil {
		copyThinking := *model.Thinking
		if len(model.Thinking.Levels) > 0 {
			copyThinking.Levels = append([]string(nil), model.Thinking.Levels...)
		}
		if len(model.Thinking.Modes) > 0 {
			copyThinking.Modes = append([]string(nil), model.Thinking.Modes...)
		}
		copyModel.Thinking = &copyThinking
	}
	if model.PriceFactor != nil {
		copyPriceFactor := *model.PriceFactor
		copyModel.PriceFactor = &copyPriceFactor
	}
	if model.QoderEnabled != nil {
		copyEnabled := *model.QoderEnabled
		copyModel.QoderEnabled = &copyEnabled
	}
	if len(model.ContextWindows) > 0 {
		copyModel.ContextWindows = append([]int(nil), model.ContextWindows...)
	}
	if len(model.ContextWindowLabels) > 0 {
		copyModel.ContextWindowLabels = append([]string(nil), model.ContextWindowLabels...)
	}
	if len(model.ReasoningEfforts) > 0 {
		copyModel.ReasoningEfforts = append([]string(nil), model.ReasoningEfforts...)
	}
	if model.PriceFactorPeak != nil {
		copyPeak := *model.PriceFactorPeak
		copyModel.PriceFactorPeak = &copyPeak
	}
	if model.PriceFactorValley != nil {
		copyValley := *model.PriceFactorValley
		copyModel.PriceFactorValley = &copyValley
	}
	if model.Config != nil {
		copyConfig := *model.Config
		if len(model.Config.OverrideHeader) > 0 {
			copyConfig.OverrideHeader = make(map[string]string, len(model.Config.OverrideHeader))
			for key, value := range model.Config.OverrideHeader {
				copyConfig.OverrideHeader[key] = value
			}
		}
		copyModel.Config = &copyConfig
	}
	return &copyModel
}

func cloneModelInfosUnique(models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	cloned := make([]*ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model == nil || model.ID == "" {
			continue
		}
		if _, exists := seen[model.ID]; exists {
			continue
		}
		seen[model.ID] = struct{}{}
		cloned = append(cloned, cloneModelInfo(model))
	}
	return cloned
}

// UnregisterClient removes a client and decrements counts for its models
// Parameters:
//   - clientID: Unique identifier for the client to remove
func (r *ModelRegistry) UnregisterClient(clientID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.unregisterClientInternal(clientID)
	r.invalidateAvailableModelsCacheLocked()
}

// unregisterClientInternal performs the actual client unregistration (internal, no locking)
func (r *ModelRegistry) unregisterClientInternal(clientID string) {
	// Structural change: bump the registration epoch before removing state.
	r.registrationEpoch.Add(1)

	models, exists := r.clientModels[clientID]
	provider, hasProvider := r.clientProviders[clientID]
	if !exists {
		if hasProvider {
			delete(r.clientProviders, clientID)
		}
		return
	}

	now := time.Now()
	for _, modelID := range models {
		if registration, isExists := r.models[modelID]; isExists {
			registration.Count--
			registration.LastUpdated = now

			// Remove quota tracking for this client
			delete(registration.QuotaExceededClients, clientID)
			if registration.SuspendedClients != nil {
				delete(registration.SuspendedClients, clientID)
			}

			if hasProvider && registration.Providers != nil {
				if count, ok := registration.Providers[provider]; ok {
					if count <= 1 {
						delete(registration.Providers, provider)
						if registration.InfoByProvider != nil {
							delete(registration.InfoByProvider, provider)
						}
					} else {
						registration.Providers[provider] = count - 1
					}
				}
			}

			log.Debugf("Decremented count for model %s, now %d clients", modelID, registration.Count)

			// Remove model if no clients remain
			if registration.Count <= 0 {
				delete(r.models, modelID)
				log.Debugf("Removed model %s as no clients remain", modelID)
			}
		}
	}

	delete(r.clientModels, clientID)
	delete(r.clientModelInfos, clientID)
	if hasProvider {
		delete(r.clientProviders, clientID)
	}
	log.Debugf("Unregistered client %s", clientID)
	// Separator line after completing client unregistration (after the summary line)
	misc.LogCredentialSeparator()
	r.triggerModelsUnregistered(provider, clientID)
}

// SetModelQuotaExceeded marks a model as quota exceeded for a specific client
// Parameters:
//   - clientID: The client that exceeded quota
//   - modelID: The model that exceeded quota
func (r *ModelRegistry) SetModelQuotaExceeded(clientID, modelID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.ensureAvailableModelsCacheLocked()

	if registration, exists := r.models[modelID]; exists {
		now := time.Now()
		registration.QuotaExceededClients[clientID] = &now
		r.invalidateAvailableModelsCacheLocked()
		log.Debugf("Marked model %s as quota exceeded for client %s", modelID, clientID)
	}
}

// ClearModelQuotaExceeded removes quota exceeded status for a model and client
// Parameters:
//   - clientID: The client to clear quota status for
//   - modelID: The model to clear quota status for
func (r *ModelRegistry) ClearModelQuotaExceeded(clientID, modelID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.ensureAvailableModelsCacheLocked()

	if registration, exists := r.models[modelID]; exists {
		delete(registration.QuotaExceededClients, clientID)
		r.invalidateAvailableModelsCacheLocked()
		// log.Debugf("Cleared quota exceeded status for model %s and client %s", modelID, clientID)
	}
}

// SuspendClientModel marks a client's model as temporarily unavailable until explicitly resumed.
// Parameters:
//   - clientID: The client to suspend
//   - modelID: The model affected by the suspension
//   - reason: Optional description for observability
func (r *ModelRegistry) SuspendClientModel(clientID, modelID, reason string) {
	if clientID == "" || modelID == "" {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.ensureAvailableModelsCacheLocked()

	registration, exists := r.models[modelID]
	if !exists || registration == nil {
		return
	}
	if registration.SuspendedClients == nil {
		registration.SuspendedClients = make(map[string]string)
	}
	if _, already := registration.SuspendedClients[clientID]; already {
		return
	}
	registration.SuspendedClients[clientID] = reason
	registration.LastUpdated = time.Now()
	r.invalidateAvailableModelsCacheLocked()
	if reason != "" {
		log.Debugf("Suspended client %s for model %s: %s", clientID, modelID, reason)
	} else {
		log.Debugf("Suspended client %s for model %s", clientID, modelID)
	}
}

// SuspendClientModelUntil marks a client's model as unavailable until the given
// deadline. A zero deadline keeps the suspension open-ended. Once the deadline
// passes the client counts toward availability again and the model listing is
// restored automatically.
// Parameters:
//   - clientID: The client to suspend
//   - modelID: The model affected by the suspension
//   - reason: Optional description for observability
//   - until: Optional auto-recovery deadline
func (r *ModelRegistry) SuspendClientModelUntil(clientID, modelID, reason string, until time.Time) {
	if clientID == "" || modelID == "" {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.ensureAvailableModelsCacheLocked()

	registration, exists := r.models[modelID]
	if !exists || registration == nil {
		return
	}
	if registration.SuspendedClients == nil {
		registration.SuspendedClients = make(map[string]string)
	}
	prevReason, already := registration.SuspendedClients[clientID]
	prevDeadline := registration.SuspendedClientDeadlines[clientID]
	if already && prevReason == reason && until.Equal(prevDeadline) {
		return
	}
	registration.SuspendedClients[clientID] = reason
	if until.IsZero() {
		if registration.SuspendedClientDeadlines != nil {
			delete(registration.SuspendedClientDeadlines, clientID)
		}
	} else {
		if registration.SuspendedClientDeadlines == nil {
			registration.SuspendedClientDeadlines = make(map[string]time.Time)
		}
		registration.SuspendedClientDeadlines[clientID] = until
	}
	registration.LastUpdated = time.Now()
	r.invalidateAvailableModelsCacheLocked()
	log.Debugf("Suspended client %s for model %s until %v: %s", clientID, modelID, until, reason)
}

// ResumeClientModel clears a previous suspension so the client counts toward availability again.
// Parameters:
//   - clientID: The client to resume
//   - modelID: The model being resumed
func (r *ModelRegistry) ResumeClientModel(clientID, modelID string) {
	if clientID == "" || modelID == "" {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.ensureAvailableModelsCacheLocked()

	registration, exists := r.models[modelID]
	if !exists || registration == nil || registration.SuspendedClients == nil {
		return
	}
	if _, ok := registration.SuspendedClients[clientID]; !ok {
		return
	}
	delete(registration.SuspendedClients, clientID)
	registration.LastUpdated = time.Now()
	r.invalidateAvailableModelsCacheLocked()
	log.Debugf("Resumed client %s for model %s", clientID, modelID)
}

// ClientSupportsModel reports whether the client registered support for modelID.
func (r *ModelRegistry) ClientSupportsModel(clientID, modelID string) bool {
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return false
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	models, exists := r.clientModels[clientID]
	if !exists || len(models) == 0 {
		return false
	}

	for _, id := range models {
		if strings.EqualFold(strings.TrimSpace(id), modelID) {
			return true
		}
	}

	return false
}

// GetAvailableModels returns all models that have at least one available client
// Parameters:
//   - handlerType: The handler type to filter models for (e.g., "openai", "claude", "gemini")
//
// Returns:
//   - []map[string]any: List of available models in the requested format
func (r *ModelRegistry) GetAvailableModels(handlerType string) []map[string]any {
	now := time.Now()

	r.mutex.RLock()
	if cache, ok := r.availableModelsCache[handlerType]; ok && (cache.expiresAt.IsZero() || now.Before(cache.expiresAt)) {
		models := cloneModelMaps(cache.models)
		r.mutex.RUnlock()
		return models
	}
	r.mutex.RUnlock()

	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.ensureAvailableModelsCacheLocked()

	if cache, ok := r.availableModelsCache[handlerType]; ok && (cache.expiresAt.IsZero() || now.Before(cache.expiresAt)) {
		return cloneModelMaps(cache.models)
	}

	models, expiresAt := r.buildAvailableModelsLocked(handlerType, now)
	r.availableModelsCache[handlerType] = availableModelsCacheEntry{
		models:    cloneModelMaps(models),
		expiresAt: expiresAt,
	}

	return models
}

func (r *ModelRegistry) buildAvailableModelsLocked(handlerType string, now time.Time) ([]map[string]any, time.Time) {
	type availableModelEntry struct {
		model             map[string]any
		registrationOrder uint64
		modelID           string
	}

	entries := make([]availableModelEntry, 0, len(r.models))
	var expiresAt time.Time

	for modelID, registration := range r.models {
		availableClients := registration.Count

		expiredClients := 0
		for _, quotaTime := range registration.QuotaExceededClients {
			if quotaTime == nil {
				continue
			}
			recoveryAt := quotaTime.Add(modelQuotaExceededWindow)
			if now.Before(recoveryAt) {
				expiredClients++
				if expiresAt.IsZero() || recoveryAt.Before(expiresAt) {
					expiresAt = recoveryAt
				}
			}
		}

		cooldownSuspended := 0
		otherSuspended := 0
		quotaAndOtherSuspended := 0
		if registration.SuspendedClients != nil {
			for clientID, reason := range registration.SuspendedClients {
				// A bounded suspension must expire on its own; otherwise the model
				// stays missing from /v1/models until some later request happens to
				// succeed on that credential. Expired entries are dropped here so
				// the maps cannot grow without bound.
				if deadline, hasDeadline := registration.SuspendedClientDeadlines[clientID]; hasDeadline && !deadline.IsZero() {
					if !now.Before(deadline) {
						delete(registration.SuspendedClients, clientID)
						delete(registration.SuspendedClientDeadlines, clientID)
						continue
					}
					// Make the listing refresh as soon as the deadline passes.
					if expiresAt.IsZero() || deadline.Before(expiresAt) {
						expiresAt = deadline
					}
				}
				if strings.EqualFold(reason, "quota") {
					cooldownSuspended++
					continue
				}
				otherSuspended++
				if quotaTime := registration.QuotaExceededClients[clientID]; quotaTime != nil && now.Before(quotaTime.Add(modelQuotaExceededWindow)) {
					quotaAndOtherSuspended++
				}
			}
		}

		// A credential-wide quota can mark the same client both quota-exceeded and
		// suspended. Count that unavailable client only once.
		effectiveClients := max(availableClients-expiredClients-otherSuspended+quotaAndOtherSuspended, 0)

		if effectiveClients > 0 || (availableClients > 0 && (expiredClients > 0 || cooldownSuspended > 0) && otherSuspended == 0) {
			model := r.convertModelToMap(registration.Info, handlerType)
			if model != nil {
				entries = append(entries, availableModelEntry{
					model:             model,
					registrationOrder: registration.RegistrationOrder,
					modelID:           modelID,
				})
			}
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].registrationOrder == entries[j].registrationOrder {
			return entries[i].modelID < entries[j].modelID
		}
		return entries[i].registrationOrder < entries[j].registrationOrder
	})

	models := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		models = append(models, entry.model)
	}

	return models, expiresAt
}

func cloneModelMaps(models []map[string]any) []map[string]any {
	cloned := make([]map[string]any, 0, len(models))
	for _, model := range models {
		if model == nil {
			cloned = append(cloned, nil)
			continue
		}
		copyModel := make(map[string]any, len(model))
		for key, value := range model {
			copyModel[key] = cloneModelMapValue(value)
		}
		cloned = append(cloned, copyModel)
	}
	return cloned
}

func modelIDFromMap(model map[string]any) (string, bool) {
	if model == nil {
		return "", false
	}
	modelID, ok := model["id"].(string)
	if !ok {
		return "", false
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return "", false
	}
	return modelID, true
}

// collectLocalAutoCandidatesLocked returns indexes of models that are locally
// eligible for auto selection (have available clients and are not disabled).
// Priority evaluation is intentionally NOT performed here because
// highestPriorityFunc may re-enter the registry (and other managers) and must
// not run while r.mutex is held.
func (r *ModelRegistry) collectLocalAutoCandidatesLocked(models []map[string]any) []int {
	candidates := make([]int, 0, len(models))
	for index, model := range models {
		modelID, ok := modelIDFromMap(model)
		if !ok {
			continue
		}
		if count := r.getModelCountLocked(modelID); count <= 0 || r.isModelDisabledForAnyAuthLocked(modelID) {
			continue
		}
		candidates = append(candidates, index)
	}
	return candidates
}

// filterTopPriorityCandidateIndexes evaluates highestPriorityFunc outside the
// registry lock and keeps only the highest-priority candidate indexes.
func (r *ModelRegistry) filterTopPriorityCandidateIndexes(handlerType string, models []map[string]any, candidateIndexes []int, priorityFunc func(handlerType, modelID string) (int, bool)) []int {
	if priorityFunc == nil || len(candidateIndexes) == 0 {
		return candidateIndexes
	}
	filtered := make([]int, 0, len(candidateIndexes))
	bestPriority := 0
	foundPriority := false
	for _, index := range candidateIndexes {
		if index < 0 || index >= len(models) {
			continue
		}
		modelID, ok := modelIDFromMap(models[index])
		if !ok {
			continue
		}
		priority, ok := priorityFunc(handlerType, modelID)
		if !ok {
			continue
		}
		if !foundPriority || priority > bestPriority {
			bestPriority = priority
			foundPriority = true
			filtered = filtered[:0]
		}
		if priority == bestPriority {
			filtered = append(filtered, index)
		}
	}
	return filtered
}

func cloneModelMapValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		copyMap := make(map[string]any, len(typed))
		for key, entry := range typed {
			copyMap[key] = cloneModelMapValue(entry)
		}
		return copyMap
	case []any:
		copySlice := make([]any, len(typed))
		for i, entry := range typed {
			copySlice[i] = cloneModelMapValue(entry)
		}
		return copySlice
	case []string:
		return append([]string(nil), typed...)
	case []int:
		return append([]int(nil), typed...)
	default:
		return value
	}
}

// GetAvailableModelsByProvider returns models available for the given provider identifier.
// Parameters:
//   - provider: Provider identifier (e.g., "codex", "gemini", "antigravity")
//
// Returns:
//   - []*ModelInfo: List of available models for the provider
func (r *ModelRegistry) GetAvailableModelsByProvider(provider string) []*ModelInfo {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return nil
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	type providerModel struct {
		count int
		info  *ModelInfo
	}

	providerModels := make(map[string]*providerModel)

	for clientID, clientProvider := range r.clientProviders {
		if clientProvider != provider {
			continue
		}
		modelIDs := r.clientModels[clientID]
		if len(modelIDs) == 0 {
			continue
		}
		clientInfos := r.clientModelInfos[clientID]
		for _, modelID := range modelIDs {
			modelID = strings.TrimSpace(modelID)
			if modelID == "" {
				continue
			}
			entry := providerModels[modelID]
			if entry == nil {
				entry = &providerModel{}
				providerModels[modelID] = entry
			}
			entry.count++
			if entry.info == nil {
				if clientInfos != nil {
					if info := clientInfos[modelID]; info != nil {
						entry.info = info
					}
				}
				if entry.info == nil {
					if reg, ok := r.models[modelID]; ok && reg != nil && reg.Info != nil {
						entry.info = reg.Info
					}
				}
			}
		}
	}

	if len(providerModels) == 0 {
		return nil
	}

	now := time.Now()
	result := make([]*ModelInfo, 0, len(providerModels))

	for modelID, entry := range providerModels {
		if entry == nil || entry.count <= 0 {
			continue
		}
		registration, ok := r.models[modelID]

		expiredClients := 0
		cooldownSuspended := 0
		otherSuspended := 0
		quotaAndOtherSuspended := 0
		if ok && registration != nil {
			if registration.QuotaExceededClients != nil {
				for clientID, quotaTime := range registration.QuotaExceededClients {
					if clientID == "" {
						continue
					}
					if p, okProvider := r.clientProviders[clientID]; !okProvider || p != provider {
						continue
					}
					if quotaTime != nil && now.Sub(*quotaTime) < modelQuotaExceededWindow {
						expiredClients++
					}
				}
			}
			if registration.SuspendedClients != nil {
				for clientID, reason := range registration.SuspendedClients {
					if clientID == "" {
						continue
					}
					if p, okProvider := r.clientProviders[clientID]; !okProvider || p != provider {
						continue
					}
					if strings.EqualFold(reason, "quota") {
						cooldownSuspended++
						continue
					}
					otherSuspended++
					if quotaTime := registration.QuotaExceededClients[clientID]; quotaTime != nil && now.Before(quotaTime.Add(modelQuotaExceededWindow)) {
						quotaAndOtherSuspended++
					}
				}
			}
		}

		availableClients := entry.count
		// A credential-wide quota can mark the same client both quota-exceeded and
		// suspended. Count that unavailable client only once.
		effectiveClients := max(availableClients-expiredClients-otherSuspended+quotaAndOtherSuspended, 0)

		if effectiveClients > 0 || (availableClients > 0 && (expiredClients > 0 || cooldownSuspended > 0) && otherSuspended == 0) {
			if entry.info != nil {
				result = append(result, cloneModelInfo(entry.info))
				continue
			}
			if ok && registration != nil && registration.Info != nil {
				result = append(result, cloneModelInfo(registration.Info))
			}
		}
	}

	return result
}

// GetModelCount returns the number of available clients for a specific model
// Parameters:
//   - modelID: The model ID to check
//
// Returns:
//   - int: Number of available clients for the model
func (r *ModelRegistry) GetModelCount(modelID string) int {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.getModelCountLocked(modelID)
}

func (r *ModelRegistry) getModelCountLocked(modelID string) int {
	if registration, exists := r.models[modelID]; exists {
		now := time.Now()

		// Count clients that have exceeded quota but haven't recovered yet
		expiredClients := 0
		for _, quotaTime := range registration.QuotaExceededClients {
			if quotaTime != nil && now.Sub(*quotaTime) < modelQuotaExceededWindow {
				expiredClients++
			}
		}
		// A credential-wide quota can mark the same client both quota-exceeded and
		// suspended. Count that unavailable client only once.
		suspendedClients := 0
		for clientID := range registration.SuspendedClients {
			if quotaTime := registration.QuotaExceededClients[clientID]; quotaTime != nil && now.Before(quotaTime.Add(modelQuotaExceededWindow)) {
				continue
			}
			suspendedClients++
		}
		result := registration.Count - expiredClients - suspendedClients
		if result < 0 {
			return 0
		}
		return result
	}
	return 0
}

// GetModelProviders returns provider identifiers that currently supply the given model
// Parameters:
//   - modelID: The model ID to check
//
// Returns:
//   - []string: Provider identifiers ordered by availability count (descending)
func (r *ModelRegistry) GetModelProviders(modelID string) []string {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	registration, exists := r.models[modelID]
	if !exists || registration == nil || len(registration.Providers) == 0 {
		var available []string
		for k := range r.models {
			available = append(available, k)
		}
		log.Debugf("GetModelProviders: modelID=%q not found (exists=%v, nil=%v, providers=%v)", modelID, exists, registration == nil, func() int {
			if registration != nil {
				return len(registration.Providers)
			}
			return 0
		}())
		return nil
	}

	type providerCount struct {
		name  string
		count int
	}
	providers := make([]providerCount, 0, len(registration.Providers))
	// suspendedByProvider := make(map[string]int)
	// if registration.SuspendedClients != nil {
	// 	for clientID := range registration.SuspendedClients {
	// 		if provider, ok := r.clientProviders[clientID]; ok && provider != "" {
	// 			suspendedByProvider[provider]++
	// 		}
	// 	}
	// }
	for name, count := range registration.Providers {
		if count <= 0 {
			continue
		}
		// adjusted := count - suspendedByProvider[name]
		// if adjusted <= 0 {
		// 	continue
		// }
		// providers = append(providers, providerCount{name: name, count: adjusted})
		providers = append(providers, providerCount{name: name, count: count})
	}
	if len(providers) == 0 {
		return nil
	}

	sort.Slice(providers, func(i, j int) bool {
		if providers[i].count == providers[j].count {
			return providers[i].name < providers[j].name
		}
		return providers[i].count > providers[j].count
	})

	result := make([]string, 0, len(providers))
	for _, item := range providers {
		result = append(result, item.name)
	}
	return result
}

// GetModelInfo returns dynamically registered ModelInfo. When provider is
// non-empty only active registrations for that provider are returned, so a
// lookup can never resolve to another provider's shadowed definition. When
// provider is empty it falls back to the global registration.
func (r *ModelRegistry) GetModelInfo(modelID, provider string) *ModelInfo {
	provider = strings.ToLower(strings.TrimSpace(provider))
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if reg, ok := r.models[modelID]; ok && reg != nil {
		if provider != "" {
			if reg.Providers != nil {
				if count, okProv := reg.Providers[provider]; okProv && count > 0 && reg.InfoByProvider != nil {
					if info, okInfo := reg.InfoByProvider[provider]; okInfo && info != nil {
						return cloneModelInfo(info)
					}
				}
			}
			return nil
		}
		// Fallback to global info (last registered) when provider is unspecified.
		return cloneModelInfo(reg.Info)
	}
	return nil
}

// convertModelToMap converts ModelInfo to the appropriate format for different handler types
func (r *ModelRegistry) convertModelToMap(model *ModelInfo, handlerType string) map[string]any {
	if model == nil {
		return nil
	}

	switch handlerType {
	case "openai":
		result := map[string]any{
			"id":       model.ID,
			"object":   "model",
			"owned_by": model.OwnedBy,
		}
		if model.Created > 0 {
			result["created"] = model.Created
		}
		if model.Type != "" {
			result["type"] = model.Type
		}
		if model.DisplayName != "" {
			result["display_name"] = model.DisplayName
		}
		if model.Version != "" {
			result["version"] = model.Version
		}
		if model.Description != "" {
			result["description"] = model.Description
		}
		if model.ContextLength > 0 {
			result["context_length"] = model.ContextLength
		}
		if model.MaxContextLength > 0 {
			result["max_context_length"] = model.MaxContextLength
		}
		if model.MaxCompletionTokens > 0 {
			result["max_completion_tokens"] = model.MaxCompletionTokens
		}
		if len(model.SupportedParameters) > 0 {
			result["supported_parameters"] = append([]string(nil), model.SupportedParameters...)
		}
		if len(model.SupportedEndpoints) > 0 {
			result["supported_endpoints"] = append([]string(nil), model.SupportedEndpoints...)
		}
		if model.QoderEnabled != nil {
			result["enabled"] = *model.QoderEnabled
		}
		if model.DisabledReason != "" {
			result["disabled_reason"] = model.DisabledReason
		}
		if len(model.ContextWindows) > 0 {
			result["context_windows"] = append([]int(nil), model.ContextWindows...)
			if len(model.ContextWindowLabels) > 0 {
				result["context_window_labels"] = append([]string(nil), model.ContextWindowLabels...)
			}
			if model.ContextWindowDefault != "" {
				result["context_window_default"] = model.ContextWindowDefault
			}
		}
		if len(model.ReasoningEfforts) > 0 {
			result["reasoning_efforts"] = append([]string(nil), model.ReasoningEfforts...)
			if model.ReasoningDefaultEffort != "" {
				result["reasoning_default_effort"] = model.ReasoningDefaultEffort
			}
		}
		if model.ReasoningCanDisable {
			result["reasoning_can_disable"] = true
		}
		if model.PriceFactor != nil {
			result["price_factor"] = *model.PriceFactor
		}
		if model.PriceFactorPeak != nil {
			result["price_factor_peak"] = *model.PriceFactorPeak
		}
		if model.PriceFactorValley != nil {
			result["price_factor_valley"] = *model.PriceFactorValley
		}
		if model.PriceFactorPeak != nil || (model.OffPeakWindowStart != "" && model.OffPeakWindowEnd != "") || model.OffPeakTimezone != "" || model.OffPeakDescription != "" {
			result["off_peak_active_now"] = model.OffPeakActive
			if model.OffPeakWindowStart != "" && model.OffPeakWindowEnd != "" {
				result["off_peak_window"] = model.OffPeakWindowStart + "-" + model.OffPeakWindowEnd
			}
			if model.OffPeakTimezone != "" {
				result["off_peak_timezone"] = model.OffPeakTimezone
			}
			if model.OffPeakDescription != "" {
				result["off_peak_description"] = model.OffPeakDescription
			}
		}
		if strings.EqualFold(model.Type, "qoder") {
			vision := model.SupportsVision
			toolCalls := model.SupportsToolCalls
			reasoning := model.ReasoningCanDisable || len(model.ReasoningEfforts) > 0
			result["supports_vision"] = vision
			result["supports_images"] = vision
			result["supports_tool_calls"] = toolCalls
			result["supports_reasoning"] = reasoning
			result["input_modalities"] = inputModalities(vision)
			result["output_modalities"] = []string{"text"}
			result["capabilities"] = map[string]any{
				"vision":     vision,
				"tool_calls": toolCalls,
				"reasoning":  reasoning,
			}
		}
		return result

	case "claude", "kiro", "antigravity":
		// Claude, Kiro, and Antigravity all use Claude-compatible format for Claude Code client
		result := map[string]any{
			"id":       model.ID,
			"object":   "model",
			"owned_by": model.OwnedBy,
		}
		if model.Created > 0 {
			result["created_at"] = model.Created
		}
		if model.Type != "" {
			result["type"] = "model"
		}
		if model.DisplayName != "" {
			result["display_name"] = model.DisplayName
		}
		// Add thinking support for Claude Code client
		// Claude Code checks for "thinking" field (simple boolean) to enable tab toggle
		// Also add "extended_thinking" for detailed budget info
		if model.Thinking != nil {
			result["thinking"] = true
			result["extended_thinking"] = map[string]any{
				"supported":       true,
				"min":             model.Thinking.Min,
				"max":             model.Thinking.Max,
				"zero_allowed":    model.Thinking.ZeroAllowed,
				"dynamic_allowed": model.Thinking.DynamicAllowed,
			}
		}
		// Include context limits so Claude Code can manage conversation
		// context correctly, especially for Copilot-proxied models whose
		// real prompt limit (128K-168K) is much lower than the 1M window
		// that Claude Code may assume for Opus 4.6 with 1M context enabled.
		if model.ContextLength > 0 {
			result["context_length"] = model.ContextLength
		}
		if model.MaxCompletionTokens > 0 {
			result["max_completion_tokens"] = model.MaxCompletionTokens
		}
		return result

	case "gemini":
		result := map[string]any{}
		if model.Name != "" {
			result["name"] = model.Name
		} else {
			result["name"] = model.ID
		}
		if model.Version != "" {
			result["version"] = model.Version
		}
		if model.DisplayName != "" {
			result["displayName"] = model.DisplayName
		}
		if model.Description != "" {
			result["description"] = model.Description
		}
		if model.InputTokenLimit > 0 {
			result["inputTokenLimit"] = model.InputTokenLimit
		}
		if model.OutputTokenLimit > 0 {
			result["outputTokenLimit"] = model.OutputTokenLimit
		}
		if len(model.SupportedGenerationMethods) > 0 {
			result["supportedGenerationMethods"] = append([]string(nil), model.SupportedGenerationMethods...)
		}
		if len(model.SupportedInputModalities) > 0 {
			result["supportedInputModalities"] = append([]string(nil), model.SupportedInputModalities...)
		}
		if len(model.SupportedOutputModalities) > 0 {
			result["supportedOutputModalities"] = append([]string(nil), model.SupportedOutputModalities...)
		}
		return result

	default:
		// Generic format
		result := map[string]any{
			"id":     model.ID,
			"object": "model",
		}
		if model.OwnedBy != "" {
			result["owned_by"] = model.OwnedBy
		}
		if model.Type != "" {
			result["type"] = model.Type
		}
		if model.Created != 0 {
			result["created"] = model.Created
		}
		return result
	}
}

// CleanupExpiredQuotas removes expired quota tracking entries
func (r *ModelRegistry) CleanupExpiredQuotas() {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	now := time.Now()
	invalidated := false

	for modelID, registration := range r.models {
		for clientID, quotaTime := range registration.QuotaExceededClients {
			if quotaTime != nil && now.Sub(*quotaTime) >= modelQuotaExceededWindow {
				delete(registration.QuotaExceededClients, clientID)
				invalidated = true
				log.Debugf("Cleaned up expired quota tracking for model %s, client %s", modelID, clientID)
			}
		}
	}
	if invalidated {
		r.invalidateAvailableModelsCacheLocked()
	}
}

// GetFirstAvailableModel returns the first available model for the given handler type.
// It uses sticky session selection: once a model succeeds, it keeps being selected until failure.
// Failed models are skipped until they recover.
//
// Parameters:
//   - handlerType: The API handler type (e.g., "openai", "claude", "gemini")
//
// Returns:
//   - string: The model ID of the first available model, or empty string if none available
//   - error: An error if no models are available
func (r *ModelRegistry) GetFirstAvailableModel(handlerType string) (string, error) {
	return r.GetFirstAvailableModelExcluding(handlerType, nil)
}

// GetFirstAvailableModelExcluding returns the first available model while skipping excluded model IDs.
// Priority callbacks are evaluated outside the registry lock so they can safely re-enter the
// registry (e.g. ClientSupportsModel) without deadlocking selection.
func (r *ModelRegistry) GetFirstAvailableModelExcluding(handlerType string, excluded map[string]struct{}) (string, error) {
	// Get all available models for this handler type
	models := r.GetAvailableModels(handlerType)
	if len(models) == 0 {
		return "", fmt.Errorf("no models available for handler type: %s", handlerType)
	}

	// Snapshot local eligibility under the lock without invoking external callbacks.
	r.mutex.Lock()
	localCandidates := r.collectLocalAutoCandidatesLocked(models)
	priorityFunc := r.highestPriorityFunc
	r.mutex.Unlock()

	// Apply exclusions BEFORE priority filtering so that excluding a top-priority model
	// falls through to the next priority tier instead of returning empty.
	if len(excluded) > 0 {
		kept := make([]int, 0, len(localCandidates))
		for _, index := range localCandidates {
			modelID, ok := modelIDFromMap(models[index])
			if !ok {
				continue
			}
			if _, skip := excluded[modelID]; skip {
				continue
			}
			kept = append(kept, index)
		}
		localCandidates = kept
	}

	if len(localCandidates) == 0 {
		return "", fmt.Errorf("no available clients for any model in handler type: %s", handlerType)
	}

	// Evaluate priority OUTSIDE the registry lock. highestPriorityFunc may call back into
	// Manager -> ClientSupportsModel, which needs r.mutex.RLock().
	filteredIndexes := r.filterTopPriorityCandidateIndexes(handlerType, models, localCandidates, priorityFunc)
	if len(filteredIndexes) == 0 {
		return "", fmt.Errorf("no available clients for any model in handler type: %s", handlerType)
	}

	candidateIDs := make(map[string]struct{}, len(filteredIndexes))
	for _, index := range filteredIndexes {
		modelID, ok := modelIDFromMap(models[index])
		if !ok {
			continue
		}
		candidateIDs[modelID] = struct{}{}
	}
	if len(candidateIDs) == 0 {
		return "", fmt.Errorf("no available clients for any model in handler type: %s", handlerType)
	}

	// Re-acquire the lock only for sticky/round-robin state mutation.
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if strings.TrimSpace(handlerType) == "" {
		// Global auto tie-break order (among same priority):
		// 1. more recently selected
		// 2. more available auth clients
		// 3. smaller modelID
		// Note: model "created" is intentionally ignored — after restart many models share similar timestamps.
		sort.Slice(filteredIndexes, func(i, j int) bool {
			leftModel := models[filteredIndexes[i]]
			rightModel := models[filteredIndexes[j]]
			leftID, _ := modelIDFromMap(leftModel)
			rightID, _ := modelIDFromMap(rightModel)

			leftSelectedAt, leftAuthCount := r.globalAutoSortMetaLocked(leftID)
			rightSelectedAt, rightAuthCount := r.globalAutoSortMetaLocked(rightID)
			if !leftSelectedAt.Equal(rightSelectedAt) {
				return leftSelectedAt.After(rightSelectedAt)
			}
			if leftAuthCount != rightAuthCount {
				return leftAuthCount > rightAuthCount
			}
			return leftID < rightID
		})
		modelID, ok := modelIDFromMap(models[filteredIndexes[0]])
		if !ok {
			return "", fmt.Errorf("no available clients for any model in handler type: %s", handlerType)
		}
		r.incrementSelectionCountLocked(modelID)
		return modelID, nil
	}

	// Initialize sticky state map if needed
	if r.stickyState == nil {
		r.stickyState = make(map[string]*stickySessionState)
	}

	// Get or create sticky state for this handler type
	state, exists := r.stickyState[handlerType]
	if !exists {
		state = &stickySessionState{}
		r.stickyState[handlerType] = state
	}

	// Check if current sticky model is still succeeding and still among top-priority candidates.
	if state.ModelID != "" && state.Success {
		if _, ok := candidateIDs[state.ModelID]; ok {
			r.incrementSelectionCountLocked(state.ModelID)
			return state.ModelID, nil
		}
		// Sticky model no longer available, disabled, excluded, or no longer top-priority.
		state.Success = false
	}

	// Find next available model starting from round-robin index within the top-priority set.
	for offset := 0; offset < len(filteredIndexes); offset++ {
		index := filteredIndexes[(r.roundRobinIndex+offset)%len(filteredIndexes)]
		modelID, ok := modelIDFromMap(models[index])
		if !ok {
			continue
		}
		r.roundRobinIndex = (index + 1) % len(models)
		state.ModelID = modelID
		state.IsAuto = true
		state.Success = true
		state.SelectionIdx = r.roundRobinIndex
		r.incrementSelectionCountLocked(modelID)
		return modelID, nil
	}

	return "", fmt.Errorf("no available clients for any model in handler type: %s", handlerType)
}

// RecordModelResult records the result of a model execution.
// This affects sticky session behavior for auto-resolved models only:
// successful results keep the model sticky, failed results trigger model switching on next request.
//
// Parameters:
//   - handlerType: The API handler type (e.g., "openai", "claude", "gemini")
//   - modelID: The resolved model ID that was used
//   - authID: The auth ID that was used for this execution
//   - success: Whether the execution succeeded
func (r *ModelRegistry) RecordModelResult(handlerType, modelID, authID string, success bool) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if r.stickyState == nil {
		return
	}

	state, exists := r.stickyState[handlerType]
	if !exists || state.ModelID != modelID || !state.IsAuto {
		return
	}

	if !success {
		state.Success = false
		log.Debugf("handler %s: auto model %s marked as failing, will switch on next auto-select", handlerType, modelID)
		r.disableAutoModelLocked(modelID, authID)
	} else {
		r.enableAutoModelLocked(modelID, authID)
	}
}

// DisableAutoModel adds a model to the disabled list, preventing it from being selected.
// The model will be excluded from auto model selection until explicitly re-enabled.
// Format: "modelID:authID"
//
// Parameters:
//   - modelID: The model ID to disable
//   - authID: The auth ID associated with this model
func (r *ModelRegistry) DisableAutoModel(modelID, authID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.disableAutoModelLocked(modelID, authID)
	r.persistDisabledAutoModelsLocked()
}

func (r *ModelRegistry) disableAutoModelLocked(modelID, authID string) {
	if r.disabledAutoModels == nil {
		r.disabledAutoModels = make(map[string]struct{})
	}
	key := modelID + ":" + authID
	r.disabledAutoModels[key] = struct{}{}
	log.Debugf("auto model disabled: %s", key)
}

func (r *ModelRegistry) isModelDisabledForAnyAuthLocked(modelID string) bool {
	if r.disabledAutoModels == nil || len(r.disabledAutoModels) == 0 {
		return false
	}
	prefix := modelID + ":"
	for key := range r.disabledAutoModels {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func (r *ModelRegistry) enableAutoModelLocked(modelID, authID string) {
	if r.disabledAutoModels == nil {
		return
	}
	key := modelID + ":" + authID
	if _, exists := r.disabledAutoModels[key]; exists {
		delete(r.disabledAutoModels, key)
		log.Debugf("auto model enabled: %s", key)
		r.persistDisabledAutoModelsLocked()
	}
}

func (r *ModelRegistry) persistDisabledAutoModelsLocked() {
	if r.disabledPersistFunc == nil {
		return
	}
	models := make([]string, 0, len(r.disabledAutoModels))
	for key := range r.disabledAutoModels {
		models = append(models, key)
	}
	r.disabledPersistFunc(models)
}

// SetDisabledPersistFunc sets the function to persist disabled auto models.
func (r *ModelRegistry) SetDisabledPersistFunc(f func(models []string)) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.disabledPersistFunc = f
}

// SetHighestPriorityFunc sets an optional callback used by auto model selection
// to score models by the highest available auth priority backing each model.
func (r *ModelRegistry) SetHighestPriorityFunc(f func(handlerType, modelID string) (int, bool)) {
	if r == nil {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.highestPriorityFunc = f
}

// EnableAutoModel removes a model from the disabled list, allowing it to be selected again.
// Format: "modelID:authID"
//
// Parameters:
//   - modelID: The model ID to enable
//   - authID: The auth ID associated with this model
func (r *ModelRegistry) EnableAutoModel(modelID, authID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.disabledAutoModels == nil {
		return
	}
	key := modelID + ":" + authID
	delete(r.disabledAutoModels, key)
	log.Debugf("auto model enabled: %s", key)
	r.persistDisabledAutoModelsLocked()
}

// IsAutoModelDisabled checks if a model is currently disabled.
//
// Parameters:
//   - modelID: The model ID to check
//   - authID: The auth ID associated with this model
//
// Returns:
//   - bool: True if the model is disabled, false otherwise
func (r *ModelRegistry) IsAutoModelDisabled(modelID, authID string) bool {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if r.disabledAutoModels == nil {
		return false
	}
	key := modelID + ":" + authID
	_, disabled := r.disabledAutoModels[key]
	return disabled
}

// GetDisabledAutoModels returns a list of all currently disabled auto models.
//
// Returns:
//   - []string: List of disabled model keys in "modelID:authID" format
func (r *ModelRegistry) GetDisabledAutoModels() []string {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if r.disabledAutoModels == nil || len(r.disabledAutoModels) == 0 {
		return nil
	}
	result := make([]string, 0, len(r.disabledAutoModels))
	for key := range r.disabledAutoModels {
		result = append(result, key)
	}
	return result
}

// LoadDisabledAutoModels loads the disabled auto models list from config.
// This replaces any existing disabled models with the ones from config.
//
// Parameters:
//   - models: List of disabled model keys in "modelID:authID" format
func (r *ModelRegistry) LoadDisabledAutoModels(models []string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.disabledAutoModels = make(map[string]struct{})
	for _, key := range models {
		if key != "" {
			r.disabledAutoModels[key] = struct{}{}
		}
	}
}

func (r *ModelRegistry) incrementSelectionCount(modelID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.incrementSelectionCountLocked(modelID)
}

func (r *ModelRegistry) incrementSelectionCountLocked(modelID string) {
	if reg, ok := r.models[modelID]; ok && reg != nil {
		reg.SelectionCount++
		reg.LastSelectedAt = time.Now()
	}
}

// globalAutoSortMetaLocked returns last-selected time and effective available auth count
// for global auto model tie-breaking. Must be called with r.mutex held.
func (r *ModelRegistry) globalAutoSortMetaLocked(modelID string) (time.Time, int) {
	if modelID == "" {
		return time.Time{}, 0
	}
	reg, ok := r.models[modelID]
	if !ok || reg == nil {
		return time.Time{}, 0
	}
	return reg.LastSelectedAt, r.getModelCountLocked(modelID)
}

// GetModelSelectionCount returns the number of times a model has been selected.
// Parameters:
//   - modelID: The model ID to check
//
// Returns:
//   - int64: The selection count
func (r *ModelRegistry) GetModelSelectionCount(modelID string) int64 {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if reg, ok := r.models[modelID]; ok && reg != nil {
		return reg.SelectionCount
	}
	return 0
}

// GetModelSelectionCounts returns selection counts for all models.
// Parameters:
//   - handlerType: The API handler type to filter models (empty for all)
//
// Returns:
//   - map[string]int64: Map of model ID to selection count
func (r *ModelRegistry) GetModelSelectionCounts(handlerType string) map[string]int64 {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	counts := make(map[string]int64)
	if handlerType == "" {
		for modelID, reg := range r.models {
			if reg != nil {
				counts[modelID] = reg.SelectionCount
			}
		}
		return counts
	}

	models := r.GetAvailableModels(handlerType)
	for _, model := range models {
		modelID, ok := model["id"].(string)
		if !ok {
			continue
		}
		if reg, ok := r.models[modelID]; ok && reg != nil {
			counts[modelID] = reg.SelectionCount
		}
	}
	return counts
}

// GetModelsForClient returns the models registered for a specific client.
// Parameters:
//   - clientID: The client identifier (typically auth file name or auth ID)
//
// Returns:
//   - []*ModelInfo: List of models registered for this client, nil if client not found
func (r *ModelRegistry) GetModelsForClient(clientID string) []*ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	modelIDs, exists := r.clientModels[clientID]
	if !exists || len(modelIDs) == 0 {
		return nil
	}

	// Try to use client-specific model infos first
	clientInfos := r.clientModelInfos[clientID]

	seen := make(map[string]struct{})
	result := make([]*ModelInfo, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		if _, dup := seen[modelID]; dup {
			continue
		}
		seen[modelID] = struct{}{}

		// Prefer client's own model info to preserve original type/owned_by
		if clientInfos != nil {
			if info, ok := clientInfos[modelID]; ok && info != nil {
				result = append(result, cloneModelInfo(info))
				continue
			}
		}
		// Fallback to global registry (for backwards compatibility)
		if reg, ok := r.models[modelID]; ok && reg.Info != nil {
			result = append(result, cloneModelInfo(reg.Info))
		}
	}
	return result
}

// LookupMetadataModelID returns the MetadataModelID for a specific model registered
// under a given client. It performs a direct O(1) map lookup without cloning the
// full ModelInfo, making it suitable for hot-path reverse alias resolution.
// Returns empty string if the client, model, or MetadataModelID is not found.
func (r *ModelRegistry) LookupMetadataModelID(clientID, modelID string) string {
	if r == nil {
		return ""
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ""
	}
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	if clientInfos, ok := r.clientModelInfos[clientID]; ok {
		if info, ok := clientInfos[modelID]; ok && info != nil {
			return strings.TrimSpace(info.MetadataModelID)
		}
	}
	if reg, ok := r.models[modelID]; ok && reg != nil && reg.Info != nil {
		return strings.TrimSpace(reg.Info.MetadataModelID)
	}
	return ""
}

func inputModalities(vision bool) []string {
	if vision {
		return []string{"text", "image"}
	}
	return []string{"text"}
}
