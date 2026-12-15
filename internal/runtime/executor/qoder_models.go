package executor

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qoder"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const qoderModelCatalogTTL = time.Hour

// The model list is fetched under the desktop client identity on purpose. Only
// the desktop response carries the promotional / anonymous models that Qoder
// launches in its assistant and app scenes first (measured: the CLI identity
// returns a `chat` bucket without them, the desktop identity returns the same
// bucket plus the event entry). Inference itself keeps using the CLI identity,
// which the upstream accepts for those keys, so the two identities never have
// to agree.
const (
	qoderModelListClientTypeHeader = "Cosy-Clienttype"
	qoderModelListClientType       = "10"
)

// qoderModelCatalogScenes are the response buckets whose entries describe
// ordinary conversational models. Chat-like scenes overlap almost completely,
// so merging them is deduplicated by key and only adds what the others are
// missing. Scene-specific variants (quest/qwork/experts/qbot) are deliberately
// excluded: they are per-scene model IDs, not general chat models.
var qoderModelCatalogScenes = []string{"chat", "assistant", "app"}

var (
	sharedQoderModelContractCache = newQoderModelContractCache()
	sharedQoderModelCatalogCache  = newQoderModelCatalogCache()
)

type QoderModelCatalog struct {
	Models    []*registry.ModelInfo
	Contracts map[string]QoderModelContract
}

type qoderModelCatalogCacheEntry struct {
	catalog   QoderModelCatalog
	fetchedAt time.Time
	source    [sha256.Size]byte
}

type qoderModelCatalogCache struct {
	mu       sync.RWMutex
	catalogs map[string]qoderModelCatalogCacheEntry
}

func newQoderModelCatalogCache() *qoderModelCatalogCache {
	return &qoderModelCatalogCache{catalogs: make(map[string]qoderModelCatalogCacheEntry)}
}

func (c *qoderModelCatalogCache) loadFresh(auth *cliproxyauth.Auth, ttl time.Duration) (QoderModelCatalog, bool) {
	entry, ok := c.loadEntry(auth)
	if !ok || time.Since(entry.fetchedAt) >= ttl {
		return QoderModelCatalog{}, false
	}
	return cloneQoderModelCatalog(entry.catalog), true
}

func (c *qoderModelCatalogCache) load(auth *cliproxyauth.Auth) (QoderModelCatalog, bool) {
	entry, ok := c.loadEntry(auth)
	if !ok {
		return QoderModelCatalog{}, false
	}
	return cloneQoderModelCatalog(entry.catalog), true
}

func (c *qoderModelCatalogCache) loadEntry(auth *cliproxyauth.Auth) (qoderModelCatalogCacheEntry, bool) {
	key := qoderSessionCacheKey(auth)
	if key == "" {
		return qoderModelCatalogCacheEntry{}, false
	}
	c.mu.RLock()
	entry, ok := c.catalogs[key]
	c.mu.RUnlock()
	if !ok || entry.source != qoderModelCatalogSource(auth) {
		return qoderModelCatalogCacheEntry{}, false
	}
	return entry, true
}

func (c *qoderModelCatalogCache) store(auth *cliproxyauth.Auth, catalog QoderModelCatalog) {
	key := qoderSessionCacheKey(auth)
	if key == "" || len(catalog.Models) == 0 {
		return
	}
	c.mu.Lock()
	c.catalogs[key] = qoderModelCatalogCacheEntry{
		catalog:   cloneQoderModelCatalog(catalog),
		fetchedAt: time.Now(),
		source:    qoderModelCatalogSource(auth),
	}
	c.mu.Unlock()
}

func qoderModelCatalogSource(auth *cliproxyauth.Auth) [sha256.Size]byte {
	creds := qoderCreds(auth)
	return sha256.Sum256([]byte(creds.accessToken + "\x00" + creds.personalAccessToken))
}

func (c *qoderModelCatalogCache) clear(authID string) {
	key := normalizeQoderModelContractCacheKey(authID)
	if key == "" {
		return
	}
	c.mu.Lock()
	delete(c.catalogs, key)
	c.mu.Unlock()
}

func cloneQoderModelCatalog(catalog QoderModelCatalog) QoderModelCatalog {
	cloned := QoderModelCatalog{
		Models:    make([]*registry.ModelInfo, 0, len(catalog.Models)),
		Contracts: make(map[string]QoderModelContract, len(catalog.Contracts)),
	}
	for _, model := range catalog.Models {
		if model == nil {
			continue
		}
		cloned.Models = append(cloned.Models, registry.CloneModelInfo(model))
	}
	for modelKey, contract := range catalog.Contracts {
		cloned.Contracts[modelKey] = contract
	}
	return cloned
}

func QoderModelCatalogRefreshDue(auth *cliproxyauth.Auth) bool {
	_, ok := sharedQoderModelCatalogCache.loadFresh(auth, qoderModelCatalogTTL)
	return !ok
}

func ClearQoderModelCatalog(authID string) {
	sharedQoderModelCatalogCache.clear(authID)
}

func ClearQoderRuntimeState(authID string) {
	ClearQoderModelContracts(authID)
	ClearQoderModelCatalog(authID)
	sharedQoderSessionCache.clear(authID)
}

func FetchQoderModelCatalog(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) QoderModelCatalog {
	if catalog, ok := sharedQoderModelCatalogCache.loadFresh(auth, qoderModelCatalogTTL); ok {
		return catalog
	}

	modelsResult, ok := fetchQoderModelArray(ctx, auth, cfg)
	if !ok {
		if catalog, cached := sharedQoderModelCatalogCache.load(auth); cached {
			log.Warnf("qoder: using cached model catalog with %d models after refresh failure", len(catalog.Models))
			return catalog
		}
		return QoderModelCatalog{}
	}

	catalog := fetchQoderModelCatalog(modelsResult, time.Now().Unix())
	log.Infof("qoder: fetched %d models from model list API", len(catalog.Models))
	if len(catalog.Models) == 0 {
		log.Warn("qoder: no models parsed from model list API")
		if cached, exists := sharedQoderModelCatalogCache.load(auth); exists {
			return cached
		}
		return QoderModelCatalog{}
	}
	sharedQoderModelCatalogCache.store(auth, catalog)
	return catalog
}

func FetchQoderModels(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) []*registry.ModelInfo {
	authID := QoderModelContractAuthID(auth)
	catalog := FetchQoderModelCatalog(ctx, auth, cfg)
	if len(catalog.Models) == 0 {
		ClearQoderModelContracts(authID)
		return registry.GetQoderModels()
	}

	StoreQoderModelContracts(authID, catalog.Contracts)
	return catalog.Models
}

type QoderModelContract struct {
	Source         string
	IsReasoning    bool
	AliyunUserType string
	// DisplayName is the model's official display name from the catalog.
	DisplayName string
	// IsVL reports whether the catalog marks the model as vision-capable.
	IsVL bool
	// MaxInputTokens is the catalog's input context window.
	MaxInputTokens int
	// Efforts is a comma-separated list of supported reasoning effort levels.
	Efforts string
	// DefaultEffort is the catalog's default reasoning effort level.
	DefaultEffort string
	// CanDisableThinking reports whether the catalog exposes a disabled state.
	CanDisableThinking bool
}

type qoderModelContract = QoderModelContract

func fetchQoderModelContract(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config, modelKey string) QoderModelContract {
	if contract, ok := LoadQoderModelContract(QoderModelContractAuthID(auth), modelKey); ok {
		return contract
	}
	// Execute/ExecuteStream must never trigger a remote model list fetch. Fall
	// back to the cached catalog (including stale entries) so the first request
	// after a cache warm still receives catalog metadata without network I/O.
	_ = ctx
	_ = cfg
	catalog, ok := sharedQoderModelCatalogCache.load(auth)
	if !ok || len(catalog.Contracts) == 0 {
		return QoderModelContract{}
	}
	if authID := QoderModelContractAuthID(auth); authID != "" {
		StoreQoderModelContracts(authID, catalog.Contracts)
	}
	normalized := normalizeQoderModelContractCacheKey(modelKey)
	if contract, found := catalog.Contracts[normalized]; found {
		return contract
	}
	return QoderModelContract{}
}

func fetchQoderModelArray(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) (gjson.Result, bool) {
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := qoderEnsureSession(ctx, auth, cfg); err != nil {
			log.Infof("qoder: no usable session found, using static model list: %v", err)
			return gjson.Result{}, false
		}

		httpClient := helps.NewProxyAwareHTTPClient(ctx, cfg, auth, 15*time.Second)
		req, err := buildQoderCosyHTTPRequest(ctx, auth, http.MethodGet, qoder.ChatBase+qoder.ModelListPath+"?Encode=1", nil)
		if err != nil {
			log.Warnf("qoder: failed to create model list request: %v", err)
			return gjson.Result{}, false
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set(qoderModelListClientTypeHeader, qoderModelListClientType)

		resp, err := httpClient.Do(req)
		if err != nil {
			if attempt == 0 && qoderIsRetryableError(err) {
				log.Warnf("qoder: retrying model list after transient error: %v", err)
				continue
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				log.Warnf("qoder: fetch models canceled: %v", err)
			} else {
				log.Warnf("qoder: using cached or static models (model list fetch failed: %v)", err)
			}
			return gjson.Result{}, false
		}

		body, err := io.ReadAll(resp.Body)
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("qoder: close model list response body error: %v", errClose)
		}
		if err != nil {
			log.Warnf("qoder: failed to read model list response: %v", err)
			return gjson.Result{}, false
		}
		if resp.StatusCode != http.StatusOK {
			if attempt == 0 && qoderIsLoginExpiredResponse(resp.StatusCode, body) {
				log.Info("qoder: model list session expired, refreshing session")
				qoderClearSession(auth)
				continue
			}
			bodyText := strings.TrimSpace(string(body))
			if len(bodyText) > 1024 {
				bodyText = bodyText[:1024] + "..."
			}
			if bodyText == "" {
				log.Warnf("qoder: model list API returned status %d", resp.StatusCode)
			} else {
				log.Warnf("qoder: model list API returned status %d: %s", resp.StatusCode, bodyText)
			}
			if attempt == 0 && qoderIsRetryableHTTPStatus(resp.StatusCode) {
				log.Warnf("qoder: retrying model list after status %d", resp.StatusCode)
				continue
			}
			return gjson.Result{}, false
		}

		modelsResult := qoderModelArray(body)
		if !modelsResult.Exists() || !modelsResult.IsArray() {
			log.Warn("qoder: model list response missing models array")
			return gjson.Result{}, false
		}
		return modelsResult, true
	}
	return gjson.Result{}, false
}

func qoderModelArray(body []byte) gjson.Result {
	root := qoderParseMaybeEncodedJSON(body)
	if root.IsArray() {
		return root
	}
	if encodedBody := strings.TrimSpace(root.Get("body").String()); encodedBody != "" {
		decoded := qoderDecodeMaybeEncodedString(encodedBody)
		if len(decoded) > 0 {
			root = qoderParseMaybeEncodedJSON(decoded)
			if root.IsArray() {
				return root
			}
		}
	}
	// Merge the conversational scene buckets first; the legacy single-array
	// paths below remain for responses that are not scene-keyed.
	if merged := qoderMergeCatalogScenes(root); merged.IsArray() {
		return merged
	}
	for _, path := range []string{"data", "models", "data.models", "data.list", "data.items", "result.models", "result.list"} {
		result := root.Get(path)
		if result.Exists() && result.IsArray() {
			return result
		}
	}
	return gjson.Result{}
}

// qoderMergeCatalogScenes merges the conversational scene buckets into one
// deduplicated model array. The upstream repeats the same entries across
// chat/assistant/app, so the union is mostly identical to the chat bucket; the
// merge exists to pick up entries that only one scene carries (Qoder's
// promotional models are first published in the assistant and app scenes).
func qoderMergeCatalogScenes(root gjson.Result) gjson.Result {
	if !root.Exists() || root.IsArray() {
		return gjson.Result{}
	}
	entries := make([]string, 0, 24)
	seen := make(map[string]struct{}, 24)
	for _, scene := range qoderModelCatalogScenes {
		bucket := root.Get(scene)
		if !bucket.IsArray() {
			continue
		}
		bucket.ForEach(func(_, entry gjson.Result) bool {
			if !entry.IsObject() {
				return true
			}
			key := normalizeQoderModelContractCacheKey(firstNonEmptyResult(entry,
				"key", "id", "model_key", "modelKey", "model", "name"))
			if key == "" {
				return true
			}
			if _, exists := seen[key]; exists {
				return true
			}
			seen[key] = struct{}{}
			entries = append(entries, entry.Raw)
			return true
		})
	}
	if len(entries) == 0 {
		return gjson.Result{}
	}
	return gjson.Parse("[" + strings.Join(entries, ",") + "]")
}

func qoderParseMaybeEncodedJSON(body []byte) gjson.Result {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return gjson.Result{}
	}
	if gjson.Valid(trimmed) {
		return gjson.Parse(trimmed)
	}
	decoded := qoderDecodeMaybeEncodedString(trimmed)
	if len(decoded) == 0 {
		return gjson.Result{}
	}
	decodedText := strings.TrimSpace(string(decoded))
	if !gjson.Valid(decodedText) {
		return gjson.Result{}
	}
	return gjson.Parse(decodedText)
}

func qoderDecodeMaybeEncodedString(encoded string) []byte {
	if encoded == "" {
		return nil
	}
	stdAlphabetIndex := make(map[rune]rune, len(qoder.CustomAlphabet)+1)
	for i, c := range qoder.CustomAlphabet {
		stdAlphabetIndex[c] = rune(qoder.StdAlphabet[i])
	}
	stdAlphabetIndex[qoder.CustomPad] = '='

	var stdBuilder strings.Builder
	for _, c := range encoded {
		mapped, ok := stdAlphabetIndex[c]
		if !ok {
			return nil
		}
		stdBuilder.WriteRune(mapped)
	}
	std := stdBuilder.String()
	n := len(std)
	if n == 0 {
		return nil
	}
	a := n / 3
	if a == 0 {
		return nil
	}
	rearranged := std[n-a:] + std[a:n-a] + std[:a]
	decoded, err := base64.StdEncoding.DecodeString(rearranged)
	if err != nil {
		return nil
	}
	return decoded
}

func QoderModelContractAuthID(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	return auth.ID
}

func fetchQoderModelCatalog(modelsResult gjson.Result, now int64) QoderModelCatalog {
	catalog := QoderModelCatalog{Contracts: make(map[string]QoderModelContract)}
	seen := make(map[string]struct{})
	modelsResult.ForEach(func(_, value gjson.Result) bool {
		model := qoderModelInfoFromResult(value, now)
		if model == nil {
			return true
		}
		key := normalizeQoderModelContractCacheKey(model.ID)
		if key == "" {
			return true
		}
		if _, ok := seen[key]; ok {
			return true
		}
		seen[key] = struct{}{}
		catalog.Models = append(catalog.Models, model)
		catalog.Contracts[key] = QoderModelContractFromResult(value)
		return true
	})
	return catalog
}

func qoderModelInfoFromResult(value gjson.Result, now int64) *registry.ModelInfo {
	id := strings.TrimSpace(firstNonEmptyResult(value,
		"key",
		"id",
		"model_key",
		"modelKey",
		"model",
		"name",
	))
	if id == "" {
		return nil
	}

	displayName := strings.TrimSpace(firstNonEmptyResult(value,
		"display_name",
		"displayName",
		"name",
		"label",
	))

	staticInfo := registry.LookupModelInfo(id, "qoder")
	if staticInfo == nil && displayName != "" {
		for _, candidate := range registry.GetQoderModels() {
			if candidate == nil {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(candidate.DisplayName), displayName) {
				staticInfo = candidate
				break
			}
		}
	}
	var model *registry.ModelInfo
	if staticInfo != nil {
		model = registry.CloneModelInfo(staticInfo)
	} else {
		model = &registry.ModelInfo{
			ID:      id,
			Object:  "model",
			Created: now,
			OwnedBy: "qoder",
			Type:    "qoder",
		}
	}
	model.ID = id
	if model.Object == "" {
		model.Object = "model"
	}
	if model.OwnedBy == "" {
		model.OwnedBy = "qoder"
	}
	if model.Type == "" {
		model.Type = "qoder"
	}
	if model.Created == 0 {
		model.Created = now
	}

	if displayName == "" {
		displayName = id
	}
	model.DisplayName = displayName

	description := strings.TrimSpace(firstNonEmptyResult(value,
		"description",
		"desc",
		"description_en",
		"descriptionEn",
	))
	if description != "" {
		model.Description = description
	} else if strings.TrimSpace(model.Description) == "" {
		model.Description = displayName + " via Qoder"
	}

	contextLength := firstPositiveIntResult(value,
		"context_length",
		"contextLength",
		"max_input_tokens",
		"maxInputTokens",
	)
	if contextLength > 0 {
		model.ContextLength = contextLength
	}
	if maxCompletionTokens := firstPositiveIntResult(value,
		"max_output_tokens",
		"maxOutputTokens",
		"max_completion_tokens",
		"maxCompletionTokens",
	); maxCompletionTokens > 0 {
		model.MaxCompletionTokens = maxCompletionTokens
	}

	// Billing signals. The upstream publishes price_factor for every entry, so
	// keep it verbatim instead of inferring cost from the is_free flag: is_free
	// only means "includes free entitlement" and can coexist with a non-zero
	// multiplier. price_factor == 0 is the only reliable zero-cost signal.
	// A JSON null passes gjson's Exists() but Float() decodes it to 0, which
	// would wrongly mark a priced model as free, so only a real number is
	// stored; null leaves PriceFactor nil (unknown).
	if priceFactor := value.Get("price_factor"); priceFactor.Type == gjson.Number {
		factor := priceFactor.Float()
		model.PriceFactor = &factor
	}
	model.IsFree = value.Get("is_free").Bool()

	// Rich capability metadata exposed through /v1/models.
	if value.Get("enable").Exists() {
		enabled := qoderTruthyResult(value.Get("enable"))
		model.QoderEnabled = &enabled
	}
	if reason := strings.TrimSpace(firstNonEmptyResult(value, "disabled_reason", "disabledReason", "disabled_message")); reason != "" {
		model.DisabledReason = reason
	}
	if windows := value.Get("context_config"); windows.Exists() && windows.IsObject() {
		var labels []string
		var lengths []int
		seen := make(map[string]bool)
		selected := 0
		windows.ForEach(func(label, conf gjson.Result) bool {
			name := strings.TrimSpace(label.String())
			tokens := int(conf.Get("token_count").Int())
			if tokens <= 0 || name == "" || seen[name] {
				return true
			}
			seen[name] = true
			if conf.Get("is_default").Bool() {
				selected = len(labels)
			}
			labels = append(labels, name)
			lengths = append(lengths, tokens)
			return true
		})
		if len(labels) > 0 {
			model.ContextWindowLabels, model.ContextWindows = labels, lengths
			model.ContextWindowDefault = labels[selected]
			if contextLength <= 0 {
				model.ContextLength = lengths[selected]
			}
		}
	}
	thinkingCfg := value.Get("thinking_config")
	if thinkingCfg.Exists() && thinkingCfg.IsObject() {
		efforts := thinkingCfg.Get("enabled.efforts")
		if efforts.Exists() && efforts.IsObject() {
			model.ReasoningEfforts = nil
			model.ReasoningDefaultEffort = ""
			for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
				if efforts.Get(level).Exists() {
					model.ReasoningEfforts = append(model.ReasoningEfforts, level)
					if model.ReasoningDefaultEffort == "" && efforts.Get(level+".is_default").Bool() {
						model.ReasoningDefaultEffort = level
					}
				}
			}
			if model.ReasoningDefaultEffort == "" && len(model.ReasoningEfforts) > 0 {
				model.ReasoningDefaultEffort = model.ReasoningEfforts[len(model.ReasoningEfforts)/2]
			}
		}
		if thinkingCfg.Get("disabled").Exists() {
			model.ReasoningCanDisable = true
		}
	}
	if model.PriceFactor != nil {
		promo := value.Get("promotion")
		peak := promo.Get("before_promotion_price_factor")
		if peak.Type == gjson.Number {
			factor := peak.Float()
			model.PriceFactorPeak = &factor
			discount := promo.Get("discount_factor")
			if discount.Type == gjson.Number && discount.Float() > 0 && discount.Float() <= 1 {
				valley := factor * discount.Float()
				model.PriceFactorValley = &valley
			}
		}
		if promo.Exists() && promo.IsObject() {
			model.OffPeakActive = promo.Get("active").Bool()
			model.OffPeakWindowStart = strings.TrimSpace(promo.Get("window_start").String())
			model.OffPeakWindowEnd = strings.TrimSpace(promo.Get("window_end").String())
			model.OffPeakTimezone = strings.TrimSpace(promo.Get("timezone").String())
			model.OffPeakDescription = strings.TrimSpace(firstNonEmptyResult(promo, "description.zh", "description.en", "description"))
		}
	}
	model.SupportsVision = qoderTruthyResult(value.Get("is_vl")) || qoderTruthyResult(value.Get("supportsImages")) || qoderTruthyResult(value.Get("vision"))
	if value.Get("supportsToolCall").Exists() {
		model.SupportsToolCalls = qoderTruthyResult(value.Get("supportsToolCall"))
	} else {
		model.SupportsToolCalls = true
	}
	if model.SupportsVision {
		model.SupportedInputModalities = []string{"TEXT", "IMAGE"}
	}

	return model
}

func QoderModelContractFromResult(value gjson.Result) QoderModelContract {
	contract := QoderModelContract{
		Source:         strings.TrimSpace(firstNonEmptyResult(value, "source", "model_source", "modelSource")),
		AliyunUserType: strings.TrimSpace(firstNonEmptyResult(value, "aliyun_user_type", "aliyunUserType", "user_type", "userType")),
		DisplayName:    strings.TrimSpace(firstNonEmptyResult(value, "display_name", "displayName", "name", "label")),
		IsVL:           qoderTruthyResult(value.Get("is_vl")) || qoderTruthyResult(value.Get("supportsImages")) || qoderTruthyResult(value.Get("vision")),
		MaxInputTokens: firstPositiveIntResult(value, "max_input_tokens", "maxInputTokens", "context_length", "contextLength"),
	}
	for _, path := range []string{"is_reasoning", "isReasoning", "reasoning", "supports_reasoning", "supportsReasoning"} {
		result := value.Get(path)
		if !result.Exists() {
			continue
		}
		contract.IsReasoning = qoderTruthyResult(result)
		break
	}
	thinking := value.Get("thinking_config")
	if thinking.Exists() && thinking.IsObject() {
		if thinking.Get("disabled").Exists() {
			contract.CanDisableThinking = true
		}
		efforts := thinking.Get("enabled.efforts")
		if efforts.Exists() && efforts.IsObject() {
			levels := make([]string, 0, 6)
			for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
				if efforts.Get(level).Exists() {
					levels = append(levels, level)
					if contract.DefaultEffort == "" && efforts.Get(level+".is_default").Bool() {
						contract.DefaultEffort = level
					}
				}
			}
			contract.Efforts = strings.Join(levels, ",")
			if contract.DefaultEffort == "" && len(levels) > 0 {
				contract.DefaultEffort = levels[len(levels)/2]
			}
		}
	}
	return contract
}

func qoderTruthyResult(result gjson.Result) bool {
	switch result.Type {
	case gjson.True:
		return true
	case gjson.False, gjson.Null:
		return false
	case gjson.Number:
		return result.Int() != 0
	default:
		text := strings.TrimSpace(strings.ToLower(result.String()))
		if text == "" {
			return false
		}
		if n, err := strconv.Atoi(text); err == nil {
			return n != 0
		}
		return text == "true" || text == "yes" || text == "on"
	}
}

func firstNonEmptyResult(value gjson.Result, paths ...string) string {
	for _, path := range paths {
		candidate := strings.TrimSpace(value.Get(path).String())
		if candidate != "" {
			return candidate
		}
	}
	return ""
}

func firstPositiveIntResult(value gjson.Result, paths ...string) int {
	for _, path := range paths {
		candidate := int(value.Get(path).Int())
		if candidate > 0 {
			return candidate
		}
	}
	return 0
}
