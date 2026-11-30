package executor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qoder"
	internalcache "github.com/router-for-me/CLIProxyAPI/v7/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

func TestQoderExecutorExecute_DoesNotUseUnknownThinkingProvider(t *testing.T) {
	var logOutput bytes.Buffer
	previousLogOutput := log.StandardLogger().Out
	previousLogLevel := log.GetLevel()
	log.SetOutput(&logOutput)
	log.SetLevel(log.DebugLevel)
	defer log.SetOutput(previousLogOutput)
	defer log.SetLevel(previousLogLevel)

	e := NewQoderExecutor(&config.Config{})
	_, err := e.Execute(context.Background(), nil, cliproxyexecutor.Request{
		Model:   "qwen3.7-max(high)",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err == nil {
		t.Fatal("expected missing access token error")
	}
	if !strings.Contains(err.Error(), "missing access token") {
		t.Fatalf("Execute() error = %v, want missing access token", err)
	}
	if strings.Contains(logOutput.String(), "thinking: unknown provider, passthrough") {
		t.Fatalf("unexpected unknown thinking provider log: %s", logOutput.String())
	}
}

func TestQoderExecutorBuildOpenAIBody_AppliesThinkingSuffix(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body, baseModel, err := e.buildOpenAIBody(cliproxyexecutor.Request{
		Model:   "qwen3.7-max(high)",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("buildOpenAIBody() error = %v", err)
	}
	if baseModel != "qwen3.7-max" {
		t.Fatalf("baseModel = %q, want %q", baseModel, "qwen3.7-max")
	}
	if got := gjson.GetBytes(body, "reasoning_effort").String(); got != "high" {
		t.Fatalf("reasoning_effort = %q, want %q, body=%s", got, "high", string(body))
	}
}

type qoderRoundTripFunc func(*http.Request) (*http.Response, error)

func (f qoderRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestFetchQoderModelCatalog_BuildsModelsAndContracts(t *testing.T) {
	// enable:false is a UI preference bit from Qoder, not a routing gate — still include the model.
	modelsResult := qoderModelArray([]byte(`{"chat":[{"key":" qwen3.7-max ","display_name":"Qwen3.7-Max","source":"quota_free","is_reasoning":true,"aliyun_user_type":"personal_basic"},{"key":"qoder-new","display_name":"Qoder New","source":"quota_paid","is_reasoning":0,"aliyun_user_type":"team_enterprise"},{"key":"cmodel","display_name":"Cantus","enable":false,"is_reasoning":true}]}`))
	catalog := fetchQoderModelCatalog(modelsResult, 123)
	if len(catalog.Models) != 3 {
		t.Fatalf("len(catalog.Models) = %d, want %d", len(catalog.Models), 3)
	}
	if len(catalog.Contracts) != 3 {
		t.Fatalf("len(catalog.Contracts) = %d, want %d", len(catalog.Contracts), 3)
	}
	if catalog.Contracts["cmodel"].IsReasoning != true {
		t.Fatal("expected cmodel contract to keep is_reasoning even when enable=false")
	}

	byID := make(map[string]*registry.ModelInfo, len(catalog.Models))
	for _, model := range catalog.Models {
		if model == nil {
			continue
		}
		byID[model.ID] = model
	}
	if byID["qwen3.7-max"] == nil {
		t.Fatal("expected qwen3.7-max model in catalog")
	}
	if byID["qwen3.7-max"].Thinking == nil {
		t.Fatal("expected known qoder model to retain static thinking metadata")
	}
	if byID["qoder-new"] == nil {
		t.Fatal("expected qoder-new model in catalog")
	}
	if byID["qoder-new"].DisplayName != "Qoder New" {
		t.Fatalf("qoder-new display name = %q, want %q", byID["qoder-new"].DisplayName, "Qoder New")
	}

	wantKnown := qoderModelContract{Source: "quota_free", IsReasoning: true, AliyunUserType: "personal_basic"}
	if got := catalog.Contracts["qwen3.7-max"]; got != wantKnown {
		t.Fatalf("contract[qwen3.7-max] = %#v, want %#v", got, wantKnown)
	}
	wantNew := qoderModelContract{Source: "quota_paid", IsReasoning: false, AliyunUserType: "team_enterprise"}
	if got := catalog.Contracts["qoder-new"]; got != wantNew {
		t.Fatalf("contract[qoder-new] = %#v, want %#v", got, wantNew)
	}
}

func TestQoderModelInfo_CarriesBillingSignals(t *testing.T) {
	// qoderModelIsFree is a test-only helper mirroring the tier order that
	// cheapestProbeModel applies to billing signals: an explicit price_factor of
	// 0 wins, a non-zero multiplier overrides is_free, and the flag is only a
	// fallback for entries that carry no multiplier at all.
	qoderModelIsFree := func(model *registry.ModelInfo) bool {
		if model == nil {
			return false
		}
		if model.PriceFactor != nil {
			return *model.PriceFactor == 0
		}
		return model.IsFree
	}

	body := []byte(`{"chat":[
		{"key":"hmodel","display_name":"HungerG","is_free":true,"price_factor":0},
		{"key":"qmodel_38max","display_name":"Qwen3.8-Max","price_factor":0.5},
		{"key":"entitled","display_name":"Entitled","is_free":true,"price_factor":0.2},
		{"key":"null-factor","display_name":"Null Factor","is_free":false,"price_factor":null},
		{"key":"no-signals","display_name":"No Signals"}
	]}`)
	catalog := fetchQoderModelCatalog(qoderModelArray(body), 1)
	byID := make(map[string]*registry.ModelInfo, len(catalog.Models))
	for _, model := range catalog.Models {
		if model != nil {
			byID[model.ID] = model
		}
	}

	hunger := byID["hmodel"]
	if hunger.PriceFactor == nil || *hunger.PriceFactor != 0 {
		t.Fatalf("hmodel price factor = %v, want 0", hunger.PriceFactor)
	}
	if !qoderModelIsFree(hunger) {
		t.Fatal("price_factor 0 must count as free")
	}

	// is_free alone is not proof of zero cost: entitlement models can still bill.
	entitled := byID["entitled"]
	if entitled.PriceFactor == nil || *entitled.PriceFactor != 0.2 {
		t.Fatalf("entitled price factor = %v, want 0.2", entitled.PriceFactor)
	}
	if qoderModelIsFree(entitled) {
		t.Fatal("is_free=true with a non-zero multiplier must not be treated as free")
	}

	paid := byID["qmodel_38max"]
	if paid.PriceFactor == nil || *paid.PriceFactor != 0.5 || qoderModelIsFree(paid) {
		t.Fatalf("qmodel_38max price factor = %v, free = %v", paid.PriceFactor, qoderModelIsFree(paid))
	}

	// A JSON null passes gjson's Exists() but must not decode to &0, which
	// would wrongly mark the model as free; nil (unknown) is kept instead.
	nullFactor := byID["null-factor"]
	if nullFactor.PriceFactor != nil {
		t.Fatalf("null-factor price factor = %v, want nil for JSON null", nullFactor.PriceFactor)
	}
	if qoderModelIsFree(nullFactor) {
		t.Fatal("price_factor null must not be treated as free via &0")
	}

	// No multiplier published: the flag is the only signal left, and nil must
	// stay distinguishable from an explicit zero.
	none := byID["no-signals"]
	if none.PriceFactor != nil {
		t.Fatalf("no-signals price factor = %v, want nil", none.PriceFactor)
	}
	if qoderModelIsFree(none) {
		t.Fatal("model without billing signals must not be reported as free")
	}
}

func TestQoderModelArray_MergesAssistantAndAppScenes(t *testing.T) {
	// Shape mirrors the live upstream response: chat carries the ordinary
	// catalog, assistant and app additionally carry the free event model.
	body := []byte(`{
		"chat":[{"key":"auto","display_name":"Auto"},{"key":"qmodel_latest","display_name":"Qwen4-Max"}],
		"assistant":[{"key":"auto","display_name":"Auto"},{"key":"qmodel_latest","display_name":"Qwen4-Max"},
		             {"key":"hmodel","display_name":"HungerG","is_free":true,"price_factor":0}],
		"app":[{"key":"auto","display_name":"Auto"},{"key":"hmodel","display_name":"HungerG","is_free":true,"price_factor":0}],
		"quest":[{"key":"quest-auto","display_name":"Auto"}]
	}`)

	merged := qoderModelArray(body)
	if !merged.IsArray() {
		t.Fatal("expected merged array")
	}
	keys := make([]string, 0, len(merged.Array()))
	merged.ForEach(func(_, entry gjson.Result) bool {
		keys = append(keys, entry.Get("key").String())
		return true
	})

	want := []string{"auto", "qmodel_latest", "hmodel"}
	if len(keys) != len(want) {
		t.Fatalf("merged keys = %v, want %v", keys, want)
	}
	for i, key := range want {
		if keys[i] != key {
			t.Fatalf("merged keys = %v, want %v", keys, want)
		}
	}
	for _, key := range keys {
		if key == "quest-auto" {
			t.Fatal("scene-specific quest models must not be merged into the chat catalog")
		}
	}
}

func TestQoderModelArray_KeepsLegacySingleBucketShape(t *testing.T) {
	// Responses without scene buckets must keep working through the legacy paths.
	legacy := qoderModelArray([]byte(`{"chat":[{"key":"auto"}]}`))
	if !legacy.IsArray() || len(legacy.Array()) != 1 {
		t.Fatalf("legacy chat shape = %v", legacy.Raw)
	}
	nested := qoderModelArray([]byte(`{"data":{"models":[{"key":"auto"},{"key":"qfmodel"}]}}`))
	if !nested.IsArray() || len(nested.Array()) != 2 {
		t.Fatalf("nested data.models shape = %v", nested.Raw)
	}
}

func TestQoderMergeCatalogScenes_EmptyWhenNoSceneBuckets(t *testing.T) {
	for _, body := range []string{`{}`, `{"unrelated":1}`, `[{"key":"auto"}]`} {
		if merged := qoderMergeCatalogScenes(gjson.Parse(body)); merged.Exists() {
			t.Fatalf("%s: expected no merge, got %v", body, merged.Raw)
		}
	}
}

func TestFetchQoderModels_UsesDynamicModelList(t *testing.T) {
	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		if requestCount != 1 {
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
		// Browser device tokens skip center jobToken and go straight to model list.
		if req.Method != http.MethodGet {
			t.Fatalf("model list method = %q, want %q", req.Method, http.MethodGet)
		}
		if req.URL.String() != qoder.ChatBase+qoder.ModelListPath+"?Encode=1" {
			t.Fatalf("model list url = %q, want %q", req.URL.String(), qoder.ChatBase+qoder.ModelListPath+"?Encode=1")
		}
		if got := req.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer COSY.") {
			t.Fatalf("Authorization = %q, want COSY bearer signature", got)
		}
		if got := req.Header.Get("Cosy-Machinetoken"); got == "" {
			t.Fatal("expected generated Cosy-Machinetoken")
		}
		if got := req.Header.Get("Cosy-Version"); got == "" {
			t.Fatal("expected Cosy-Version header")
		}
		if got := req.Header.Get("Cosy-Clienttype"); got != qoderModelListClientType {
			t.Fatalf("Cosy-Clienttype = %q, want %q", got, qoderModelListClientType)
		}
		encodedResponse := customBase64Encode([]byte(`{"chat":[{"key":"qwen3.7-max","display_name":"Qwen3.7-Max"},{"key":"qoder-new","display_name":"Qoder New"}]}`))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"body":"` + encodedResponse + `"}`)),
			Request:    req,
		}, nil
	}))

	models := FetchQoderModels(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{
			"login_method":  "browser",
			"access_token":  "token",
			"refresh_token": "stale-refresh",
			"uid":           "user-1",
			"machine_id":    "machine-1",
		},
	}, &config.Config{})
	if len(models) != 2 {
		t.Fatalf("len(models) = %d, want %d", len(models), 2)
	}

	byID := make(map[string]*registry.ModelInfo, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		byID[model.ID] = model
	}
	if byID["qwen3.7-max"] == nil {
		t.Fatal("expected qwen3.7-max from dynamic model list")
	}
	if byID["qwen3.7-max"].Thinking == nil {
		t.Fatal("expected known qoder model to retain static thinking metadata")
	}
	if byID["qoder-new"] == nil {
		t.Fatal("expected qoder-new from dynamic model list")
	}
	if byID["qoder-new"].DisplayName != "Qoder New" {
		t.Fatalf("qoder-new display name = %q, want %q", byID["qoder-new"].DisplayName, "Qoder New")
	}
	if byID["qoder-new"].Type != "qoder" {
		t.Fatalf("qoder-new type = %q, want %q", byID["qoder-new"].Type, "qoder")
	}
}

func TestQoderEnsureSession_ReusesCachedBrowserSessionAcrossAuthClones(t *testing.T) {
	const authID = "qoder-browser-session-cache"
	ClearQoderRuntimeState(authID)
	t.Cleanup(func() { ClearQoderRuntimeState(authID) })

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		t.Fatalf("browser device tokens must not call upstream during ensureSession: %s %s", req.Method, req.URL.String())
		return nil, nil
	}))

	newAuth := func() *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID: authID,
			Metadata: map[string]any{
				"login_method": "browser",
				"access_token": "browser-device-token",
				"machine_id":   "browser-machine-id",
				"uid":          "u1",
			},
		}
	}

	firstSession, err := qoderEnsureSession(ctx, newAuth(), &config.Config{})
	if err != nil {
		t.Fatalf("first qoderEnsureSession() error = %v", err)
	}
	if firstSession.sessionAccessToken != "browser-device-token" {
		t.Fatalf("first session token = %q, want browser device token", firstSession.sessionAccessToken)
	}
	secondAuth := newAuth()
	secondSession, err := qoderEnsureSession(ctx, secondAuth, &config.Config{})
	if err != nil {
		t.Fatalf("second qoderEnsureSession() error = %v", err)
	}
	if requestCount != 0 {
		t.Fatalf("upstream request count = %d, want 0", requestCount)
	}
	if secondSession.sessionAccessToken != firstSession.sessionAccessToken {
		t.Fatalf("cached session token = %q, want %q", secondSession.sessionAccessToken, firstSession.sessionAccessToken)
	}
	if secondSession.machineToken == "" || secondSession.machineType == "" {
		t.Fatal("expected cached machine identity fields")
	}
	if got, _ := secondAuth.Metadata["security_oauth_token"].(string); got != "browser-device-token" {
		t.Fatalf("second auth session token = %q, want browser device token", got)
	}
}

func TestQoderExecutorProbeAuthCallsUpstream(t *testing.T) {
	const authID = "qoder-probe-auth"
	ClearQoderRuntimeState(authID)
	t.Cleanup(func() { ClearQoderRuntimeState(authID) })

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		if req.Method != http.MethodGet || req.URL.String() != qoder.ChatBase+qoder.ModelListPath+"?Encode=1" {
			t.Fatalf("probe request = %s %s, want Qoder model list", req.Method, req.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"chat":[]}`)),
			Request:    req,
		}, nil
	}))
	auth := &cliproxyauth.Auth{
		ID: authID,
		Metadata: map[string]any{
			"access_token":         "oauth-token",
			"security_oauth_token": "session-token",
			"refresh_token":        "refresh-token",
			"user_type":            "personal_standard",
			"machine_id":           "machine-id",
			"machine_token":        "machine-token",
			"machine_type":         "machine-type",
			"uid":                  "user-1",
		},
	}

	if err := NewQoderExecutor(&config.Config{}).ProbeAuth(ctx, auth); err != nil {
		t.Fatalf("ProbeAuth() error = %v", err)
	}
	if requestCount != 1 {
		t.Fatalf("probe request count = %d, want 1", requestCount)
	}
}

func TestQoderEnsureSessionPersistsPATMachineIdentity(t *testing.T) {
	const authID = "qoder-pat-machine-migration"
	ClearQoderRuntimeState(authID)
	t.Cleanup(func() { ClearQoderRuntimeState(authID) })

	legacyMachineID := qoder.GenerateMachineID("cliproxy", "00:00:00:00:00:00", "server", "x86_64")
	manager := cliproxyauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &cliproxyauth.Auth{
		ID:       authID,
		Provider: "qoder",
		Metadata: map[string]any{
			"personal_access_token": "pat-token",
			"access_token":          "pat-token",
			"machine_id":            legacyMachineID,
			"security_oauth_token":  "stale-session",
			"refresh_token":         "stale-refresh",
			"user_type":             "personal_standard",
			"machine_token":         "stale-machine-token",
			"machine_type":          "stale-machine-type",
		},
	}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"id":"u1","securityOauthToken":"session-token","refreshToken":"refresh-token","userType":"personal_standard"}`)),
			Request:    req,
		}, nil
	}))
	executor := NewQoderExecutor(&config.Config{})
	executor.SetAuthMetadataUpdater(func(ctx context.Context, id string, updates map[string]any, deletes []string) error {
		_, err := manager.MergeMetadata(ctx, id, updates, deletes)
		return err
	})

	firstAuth, _ := manager.GetByID(authID)
	if _, err := executor.ensureSession(ctx, firstAuth); err != nil {
		t.Fatalf("first ensureSession() error = %v", err)
	}
	persisted, _ := manager.GetByID(authID)
	wantMachineID := qoder.GeneratePATMachineID("pat-token")
	if got, _ := persisted.Metadata["machine_id"].(string); got != wantMachineID {
		t.Fatalf("persisted machine_id = %q, want %q", got, wantMachineID)
	}
	for _, key := range []string{"security_oauth_token", "refresh_token", "user_type", "machine_token", "machine_type"} {
		if _, ok := persisted.Metadata[key]; ok {
			t.Fatalf("persisted metadata still contains %q", key)
		}
	}

	secondAuth, _ := manager.GetByID(authID)
	if _, err := executor.ensureSession(ctx, secondAuth); err != nil {
		t.Fatalf("second ensureSession() error = %v", err)
	}
	if requestCount != 1 {
		t.Fatalf("job token exchange count = %d, want 1", requestCount)
	}
}

func TestFetchQoderModelCatalog_UsesStaleCatalogAfterRefreshFailure(t *testing.T) {
	const authID = "qoder-stale-model-catalog"
	ClearQoderRuntimeState(authID)
	t.Cleanup(func() { ClearQoderRuntimeState(authID) })

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		if requestCount == 1 {
			encodedResponse := customBase64Encode([]byte(`{"chat":[{"key":"qoder-dynamic","display_name":"Qoder Dynamic","source":"quota_free"}]}`))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(encodedResponse)),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"temporary failure"}`)),
			Request:    req,
		}, nil
	}))
	auth := &cliproxyauth.Auth{
		ID: authID,
		Metadata: map[string]any{
			"access_token":         "ide-oauth-token",
			"security_oauth_token": "session-token",
			"machine_id":           "ide-machine-id",
			"machine_token":        "ide-machine-token",
			"machine_type":         "ide-machine-type",
			"uid":                  "u1",
		},
	}

	firstCatalog := FetchQoderModelCatalog(ctx, auth, &config.Config{})
	if len(firstCatalog.Models) != 1 || firstCatalog.Models[0].ID != "qoder-dynamic" {
		t.Fatalf("first catalog = %#v, want qoder-dynamic", firstCatalog.Models)
	}

	key := qoderSessionCacheKey(auth)
	sharedQoderModelCatalogCache.mu.Lock()
	entry := sharedQoderModelCatalogCache.catalogs[key]
	entry.fetchedAt = time.Now().Add(-2 * qoderModelCatalogTTL)
	sharedQoderModelCatalogCache.catalogs[key] = entry
	sharedQoderModelCatalogCache.mu.Unlock()

	staleCatalog := FetchQoderModelCatalog(ctx, auth, &config.Config{})
	if len(staleCatalog.Models) != 1 || staleCatalog.Models[0].ID != "qoder-dynamic" {
		t.Fatalf("stale catalog = %#v, want qoder-dynamic", staleCatalog.Models)
	}
	if contract := staleCatalog.Contracts["qoder-dynamic"]; contract.Source != "quota_free" {
		t.Fatalf("stale contract source = %q, want %q", contract.Source, "quota_free")
	}
	if requestCount != 3 {
		t.Fatalf("model list request count = %d, want 3", requestCount)
	}
}

func TestFetchQoderModels_FallsBackToStaticModelsOnAPIError(t *testing.T) {
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"upstream failure"}`)),
			Request:    req,
		}, nil
	}))

	models := FetchQoderModels(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{"access_token": "token"},
	}, &config.Config{})

	if len(models) != len(registry.GetQoderModels()) {
		t.Fatalf("len(models) = %d, want static fallback size %d", len(models), len(registry.GetQoderModels()))
	}
	seenKnown := false
	for _, model := range models {
		if model != nil && model.ID == "qmodel_latest" {
			seenKnown = true
			break
		}
	}
	if !seenKnown {
		t.Fatal("expected static fallback to include qmodel_latest")
	}
}

func TestFetchQoderModels_UsesCosySignature(t *testing.T) {
	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			if req.URL.String() != qoder.CenterBase+"/algo/api/v3/user/jobToken?Encode=1" {
				t.Fatalf("exchange url = %q, want %q", req.URL.String(), qoder.CenterBase+"/algo/api/v3/user/jobToken?Encode=1")
			}
			encodedBody, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("ReadAll(exchange body) error = %v", err)
			}
			outer := gjson.ParseBytes(decodeQoderBodyForTest(t, string(encodedBody)))
			inner := gjson.Parse(outer.Get("payload").String())
			if got := inner.Get("personalToken").String(); got != "qdr_pat_token" {
				t.Fatalf("personalToken = %q, want %q", got, "qdr_pat_token")
			}
			if got := inner.Get("securityOauthToken").String(); got != "" {
				t.Fatalf("securityOauthToken = %q, want empty for PAT exchange", got)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"u1","name":"Qoder User","securityOauthToken":"session-token","refreshToken":"refresh-token","userType":"personal_standard"}`)),
				Request:    req,
			}, nil
		case 2:
			if req.Method != http.MethodGet {
				t.Fatalf("method = %q, want %q", req.Method, http.MethodGet)
			}
			if req.URL.String() != qoder.ChatBase+qoder.ModelListPath+"?Encode=1" {
				t.Fatalf("request url = %q, want %q", req.URL.String(), qoder.ChatBase+qoder.ModelListPath+"?Encode=1")
			}
			if got := req.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer COSY.") {
				t.Fatalf("Authorization = %q, want COSY bearer signature", got)
			}
			if got := req.Header.Get("Cosy-Key"); got == "" {
				t.Fatal("expected Cosy-Key header")
			}
			if got := req.Header.Get("Cosy-Date"); got == "" {
				t.Fatal("expected Cosy-Date header")
			}
			wantSigPath := strings.TrimPrefix(qoder.ModelListPath, "/algo")
			if got := req.Header.Get("Cosy-Sigpath"); got != wantSigPath {
				t.Fatalf("Cosy-Sigpath = %q, want %q", got, wantSigPath)
			}
			if got := req.Header.Get("Cosy-Bodyhash"); got == "" {
				t.Fatal("expected Cosy-Bodyhash header")
			}
			if got := req.Header.Get("Cosy-Machinetoken"); got == "" || got == "m1" {
				t.Fatalf("Cosy-Machinetoken = %q, want generated session token", got)
			}
			encodedResponse := customBase64Encode([]byte(`{"chat":[{"key":"qwen3.7-max","display_name":"Qwen3.7-Max"}]}`))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(encodedResponse)),
				Request:    req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
	}))

	models := FetchQoderModels(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{"auth_method": "pat", "personal_access_token": "qdr_pat_token", "uid": "u1", "machine_id": "m1"},
	}, &config.Config{})
	if len(models) != 1 {
		t.Fatalf("len(models) = %d, want %d", len(models), 1)
	}
}

func TestQoderNormalizePATMachineIdentity_IsolatesLegacyMachineID(t *testing.T) {
	legacyMachineID := qoder.GenerateMachineID("cliproxy", "00:00:00:00:00:00", "server", "x86_64")
	stale := qoderCredentials{
		personalAccessToken: "qdr_pat_token_a",
		sessionAccessToken:  "stale-session-token",
		refreshToken:        "stale-refresh-token",
		userType:            "personal_standard",
		machineID:           legacyMachineID,
		machineToken:        "stale-machine-token",
		machineType:         "stale-machine-type",
	}

	normalized, changed := qoderNormalizePATMachineIdentity(stale)
	if !changed {
		t.Fatal("expected legacy PAT machine identity to be migrated")
	}
	if normalized.machineID != qoder.GeneratePATMachineID(stale.personalAccessToken) {
		t.Fatalf("machineID = %q, want PAT-isolated machine id", normalized.machineID)
	}
	if normalized.machineID == legacyMachineID {
		t.Fatal("expected PAT machine id to differ from legacy shared machine id")
	}
	if normalized.sessionAccessToken != "" || normalized.refreshToken != "" || normalized.machineToken != "" || normalized.machineType != "" {
		t.Fatal("expected session fields to be cleared during machine identity migration")
	}

	other, otherChanged := qoderNormalizePATMachineIdentity(qoderCredentials{
		personalAccessToken: "qdr_pat_token_b",
		machineID:           legacyMachineID,
	})
	if !otherChanged {
		t.Fatal("expected second legacy PAT machine identity to be migrated")
	}
	if normalized.machineID == other.machineID {
		t.Fatal("expected different PATs to use different machine ids")
	}
}

func TestFetchQoderModels_RefreshesExpiredPATSession(t *testing.T) {
	const personalAccessToken = "qdr_pat_token"
	auth := &cliproxyauth.Auth{
		ID:       "qoder-pat-expired-session.json",
		Provider: "qoder",
		Metadata: map[string]any{
			"auth_method":           "pat",
			"access_token":          personalAccessToken,
			"personal_access_token": personalAccessToken,
			"security_oauth_token":  "stale-session-token",
			"refresh_token":         "stale-refresh-token",
			"user_type":             "personal_standard",
			"uid":                   "u1",
			"machine_id":            qoder.GeneratePATMachineID(personalAccessToken),
			"machine_token":         "stale-machine-token",
			"machine_type":          "stale-machine-type",
		},
	}
	ClearQoderRuntimeState(auth.ID)
	t.Cleanup(func() { ClearQoderRuntimeState(auth.ID) })

	requestCount := 0
	refreshedMachineToken := ""
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			if req.Method != http.MethodGet {
				t.Fatalf("first request method = %q, want %q", req.Method, http.MethodGet)
			}
			if got := req.Header.Get("Cosy-Machinetoken"); got != "stale-machine-token" {
				t.Fatalf("first Cosy-Machinetoken = %q, want stale session token", got)
			}
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"code":"105","message":"Login expired"}`)),
				Request:    req,
			}, nil
		case 2:
			if req.Method != http.MethodPost {
				t.Fatalf("exchange method = %q, want %q", req.Method, http.MethodPost)
			}
			encodedBody, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("ReadAll(exchange body) error = %v", err)
			}
			outer := gjson.ParseBytes(decodeQoderBodyForTest(t, string(encodedBody)))
			inner := gjson.Parse(outer.Get("payload").String())
			if got := inner.Get("personalToken").String(); got != personalAccessToken {
				t.Fatalf("personalToken = %q, want PAT source token", got)
			}
			if got := inner.Get("securityOauthToken").String(); got != "" {
				t.Fatalf("securityOauthToken = %q, want empty for PAT refresh", got)
			}
			if got := req.Header.Get("Cosy-Machineid"); got != qoder.GeneratePATMachineID(personalAccessToken) {
				t.Fatalf("Cosy-Machineid = %q, want PAT-isolated machine id", got)
			}
			refreshedMachineToken = req.Header.Get("Cosy-Machinetoken")
			if refreshedMachineToken == "" || refreshedMachineToken == "stale-machine-token" {
				t.Fatalf("Cosy-Machinetoken = %q, want refreshed machine token", refreshedMachineToken)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"u1","name":"Qoder User","securityOauthToken":"fresh-session-token","refreshToken":"fresh-refresh-token","userType":"personal_standard"}`)),
				Request:    req,
			}, nil
		case 3:
			if req.Method != http.MethodGet {
				t.Fatalf("retry request method = %q, want %q", req.Method, http.MethodGet)
			}
			if got := req.Header.Get("Cosy-Machinetoken"); got != refreshedMachineToken {
				t.Fatalf("retry Cosy-Machinetoken = %q, want %q", got, refreshedMachineToken)
			}
			encodedResponse := customBase64Encode([]byte(`{"chat":[{"key":"qwen3.7-max","display_name":"Qwen3.7-Max"}]}`))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(encodedResponse)),
				Request:    req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
	}))

	models := FetchQoderModels(ctx, auth, &config.Config{})
	if len(models) != 1 {
		t.Fatalf("len(models) = %d, want %d", len(models), 1)
	}
	if requestCount != 3 {
		t.Fatalf("requestCount = %d, want %d", requestCount, 3)
	}
}

func TestQoderExecutorExecute_RefreshesExpiredSessionFromModelList(t *testing.T) {
	requestCount := 0
	refreshedMachineToken := ""
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			if req.Method != http.MethodGet {
				t.Fatalf("first request method = %q, want %q", req.Method, http.MethodGet)
			}
			if req.URL.String() != qoder.ChatBase+qoder.ModelListPath+"?Encode=1" {
				t.Fatalf("first request url = %q, want %q", req.URL.String(), qoder.ChatBase+qoder.ModelListPath+"?Encode=1")
			}
			if got := req.Header.Get("Cosy-Machinetoken"); got != "stale-machine-token" {
				t.Fatalf("first Cosy-Machinetoken = %q, want stale session token", got)
			}
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"code":"105","message":"Login expired"}`)),
				Request:    req,
			}, nil
		case 2:
			// Browser device tokens rebuild local machine identity without jobToken exchange.
			if req.Method != http.MethodGet {
				t.Fatalf("model list retry method = %q, want %q", req.Method, http.MethodGet)
			}
			if req.URL.String() != qoder.ChatBase+qoder.ModelListPath+"?Encode=1" {
				t.Fatalf("model list retry url = %q", req.URL.String())
			}
			refreshedMachineToken = req.Header.Get("Cosy-Machinetoken")
			if refreshedMachineToken == "" || refreshedMachineToken == "stale-machine-token" {
				t.Fatalf("Cosy-Machinetoken = %q, want regenerated machine token", refreshedMachineToken)
			}
			encodedResponse := customBase64Encode([]byte(`{"chat":[{"key":"qwen3.7-max","display_name":"Qwen3.7-Max","source":"quota_free"}]}`))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"body":"` + encodedResponse + `"}`)),
				Request:    req,
			}, nil
		case 3:
			if req.Method != http.MethodPost {
				t.Fatalf("chat method = %q, want %q", req.Method, http.MethodPost)
			}
			if req.URL.String() != qoder.ChatBase+qoder.ChatPath+"?"+qoder.ChatQueryExtra {
				t.Fatalf("chat url = %q, want %q", req.URL.String(), qoder.ChatBase+qoder.ChatPath+"?"+qoder.ChatQueryExtra)
			}
			if got := req.Header.Get("x-model-source"); got != "quota_free" {
				t.Fatalf("x-model-source = %q, want %q", got, "quota_free")
			}
			if got := req.Header.Get("Cosy-Machinetoken"); got != refreshedMachineToken {
				t.Fatalf("chat Cosy-Machinetoken = %q, want %q", got, refreshedMachineToken)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("data: {\"body\":\"{\\\"choices\\\":[{\\\"delta\\\":{\\\"content\\\":\\\"ok\\\"},\\\"finish_reason\\\":\\\"stop\\\"}]}\"}\n\ndata: [DONE]\n")),
				Request:    req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
	}))

	auth := &cliproxyauth.Auth{
		ID: "qoder-auth-refresh",
		Metadata: map[string]any{
			"login_method":         "browser",
			"access_token":         "source-token",
			"security_oauth_token": "stale-session-token",
			"refresh_token":        "stale-refresh-token",
			"user_type":            "personal_standard",
			"uid":                  "u1",
			"machine_id":           "m1",
			"machine_token":        "stale-machine-token",
			"machine_type":         "stale-machine-type",
		},
	}
	models := FetchQoderModels(ctx, auth, &config.Config{})
	if len(models) != 1 {
		t.Fatalf("len(models) = %d, want %d", len(models), 1)
	}
	if requestCount != 2 {
		t.Fatalf("requestCount after model list = %d, want 2", requestCount)
	}
	if got, _ := auth.Metadata["refresh_token"].(string); got != "stale-refresh-token" {
		t.Fatalf("browser refresh_token cleared unexpectedly: %q", got)
	}

	e := NewQoderExecutor(&config.Config{})
	_, err := e.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "qwen3.7-max",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if requestCount != 3 {
		t.Fatalf("requestCount = %d, want 3", requestCount)
	}
}

func TestQoderExecutorExecute_UsesCachedContractWithoutModelListFetch(t *testing.T) {
	const authID = "qoder-auth"
	ClearQoderModelContracts(authID)
	defer ClearQoderModelContracts(authID)
	StoreQoderModelContracts(authID, map[string]qoderModelContract{
		"qwen3.7-max": {
			Source:         "quota_free",
			IsReasoning:    true,
			AliyunUserType: "personal_basic",
		},
	})

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		// Browser device tokens skip jobToken and go straight to chat.
		if requestCount != 1 {
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
		if req.URL.String() != qoder.ChatBase+qoder.ChatPath+"?"+qoder.ChatQueryExtra {
			t.Fatalf("chat url = %q, want %q", req.URL.String(), qoder.ChatBase+qoder.ChatPath+"?"+qoder.ChatQueryExtra)
		}
		if got := req.Header.Get("x-model-source"); got != "quota_free" {
			t.Fatalf("x-model-source = %q, want %q", got, "quota_free")
		}
		encodedBody, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatalf("ReadAll(req.Body) error = %v", err)
		}
		decodedBody := decodeQoderBodyForTest(t, string(encodedBody))
		if got := gjson.GetBytes(decodedBody, "model_config.source").String(); got != "quota_free" {
			t.Fatalf("model_config.source = %q, want %q", got, "quota_free")
		}
		if got := gjson.GetBytes(decodedBody, "model_config.is_reasoning").Bool(); !got {
			t.Fatal("expected model_config.is_reasoning = true")
		}
		if got := gjson.GetBytes(decodedBody, "chat_context.extra.modelConfig.source").String(); got != "quota_free" {
			t.Fatalf("chat_context.extra.modelConfig.source = %q, want %q", got, "quota_free")
		}
		if got := gjson.GetBytes(decodedBody, "chat_context.extra.modelConfig.is_reasoning").Bool(); !got {
			t.Fatal("expected chat_context.extra.modelConfig.is_reasoning = true")
		}
		if got := gjson.GetBytes(decodedBody, "aliyun_user_type").String(); got != "personal_basic" {
			t.Fatalf("aliyun_user_type = %q, want %q", got, "personal_basic")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("data: {\"body\":\"{\\\"choices\\\":[{\\\"delta\\\":{\\\"content\\\":\\\"ok\\\"},\\\"finish_reason\\\":\\\"stop\\\"}]}\"}\n\ndata: [DONE]\n")),
			Request:    req,
		}, nil
	}))

	e := NewQoderExecutor(&config.Config{})
	_, err := e.Execute(ctx, &cliproxyauth.Auth{
		ID: authID,
		Metadata: map[string]any{
			"login_method": "browser",
			"access_token": "token",
			"uid":          "u1",
			"machine_id":   "m1",
		},
	}, cliproxyexecutor.Request{
		Model:   "qwen3.7-max",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
}

func TestQoderExecutorExecute_UsesDynamicModelContract(t *testing.T) {
	const authID = "qoder-dynamic-auth"
	ClearQoderModelContracts(authID)
	defer ClearQoderModelContracts(authID)

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			if req.URL.String() != qoder.ChatBase+qoder.ModelListPath+"?Encode=1" {
				t.Fatalf("model list url = %q, want %q", req.URL.String(), qoder.ChatBase+qoder.ModelListPath+"?Encode=1")
			}
			encodedResponse := customBase64Encode([]byte(`{"chat":[{"key":"qwen3.7-max","display_name":"Qwen3.7-Max","source":"quota_free","is_reasoning":true,"aliyun_user_type":"personal_basic"}]}`))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"body":"` + encodedResponse + `"}`)),
				Request:    req,
			}, nil
		case 2:
			if req.URL.String() != qoder.ChatBase+qoder.ChatPath+"?"+qoder.ChatQueryExtra {
				t.Fatalf("chat url = %q, want %q", req.URL.String(), qoder.ChatBase+qoder.ChatPath+"?"+qoder.ChatQueryExtra)
			}
			if got := req.Header.Get("x-model-source"); got != "quota_free" {
				t.Fatalf("x-model-source = %q, want %q", got, "quota_free")
			}
			encodedBody, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("ReadAll(req.Body) error = %v", err)
			}
			decodedBody := decodeQoderBodyForTest(t, string(encodedBody))
			if got := gjson.GetBytes(decodedBody, "model_config.source").String(); got != "quota_free" {
				t.Fatalf("model_config.source = %q, want %q", got, "quota_free")
			}
			if got := gjson.GetBytes(decodedBody, "model_config.is_reasoning").Bool(); !got {
				t.Fatal("expected model_config.is_reasoning = true")
			}
			if got := gjson.GetBytes(decodedBody, "chat_context.extra.modelConfig.is_reasoning").Bool(); !got {
				t.Fatal("expected chat_context.extra.modelConfig.is_reasoning = true")
			}
			if got := gjson.GetBytes(decodedBody, "aliyun_user_type").String(); got != "personal_basic" {
				t.Fatalf("aliyun_user_type = %q, want %q", got, "personal_basic")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("data: {\"body\":\"{\\\"choices\\\":[{\\\"delta\\\":{\\\"content\\\":\\\"ok\\\"},\\\"finish_reason\\\":\\\"stop\\\"}]}\"}\n\ndata: [DONE]\n")),
				Request:    req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s", requestCount, req.URL.String())
			return nil, nil
		}
	}))

	auth := &cliproxyauth.Auth{
		ID: authID,
		Metadata: map[string]any{
			"login_method": "browser",
			"access_token": "token",
			"uid":          "u1",
			"machine_id":   "m1",
		},
	}
	models := FetchQoderModels(ctx, auth, &config.Config{})
	if len(models) != 1 {
		t.Fatalf("len(models) = %d, want %d", len(models), 1)
	}

	e := NewQoderExecutor(&config.Config{})
	_, err := e.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "qwen3.7-max",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
}

func TestQoderModelContractCache_StoresNormalizesAndClears(t *testing.T) {
	ClearQoderModelContracts("auth-a")
	ClearQoderModelContracts("auth-b")

	if got, ok := LoadQoderModelContract(" auth-a ", " qwen3.7-max "); ok || got != (qoderModelContract{}) {
		t.Fatalf("LoadQoderModelContract() before store = (%#v, %v), want zero value and false", got, ok)
	}

	wantA := qoderModelContract{Source: "quota_free", IsReasoning: true, AliyunUserType: "personal_basic"}
	wantB := qoderModelContract{Source: "quota_paid", IsReasoning: false, AliyunUserType: "team_enterprise"}
	StoreQoderModelContracts(" AUTH-A ", map[string]qoderModelContract{" QWEN3.7-MAX ": wantA})
	StoreQoderModelContracts(" auth-b ", map[string]qoderModelContract{"qwen3.7-max": wantB})

	if got, ok := LoadQoderModelContract("auth-a", "qwen3.7-max"); !ok || got != wantA {
		t.Fatalf("LoadQoderModelContract(auth-a) = (%#v, %v), want (%#v, true)", got, ok, wantA)
	}
	if got, ok := LoadQoderModelContract("  aUtH-A  ", "  qWeN3.7-MaX  "); !ok || got != wantA {
		t.Fatalf("LoadQoderModelContract(normalized auth-a) = (%#v, %v), want (%#v, true)", got, ok, wantA)
	}
	if got, ok := LoadQoderModelContract("AUTH-B", "QWEN3.7-MAX"); !ok || got != wantB {
		t.Fatalf("LoadQoderModelContract(auth-b) = (%#v, %v), want (%#v, true)", got, ok, wantB)
	}

	ClearQoderModelContracts(" auth-a ")
	if got, ok := LoadQoderModelContract("auth-a", "qwen3.7-max"); ok || got != (qoderModelContract{}) {
		t.Fatalf("LoadQoderModelContract(auth-a) after clear = (%#v, %v), want zero value and false", got, ok)
	}
	if got, ok := LoadQoderModelContract("auth-b", "qwen3.7-max"); !ok || got != wantB {
		t.Fatalf("LoadQoderModelContract(auth-b) after clearing auth-a = (%#v, %v), want (%#v, true)", got, ok, wantB)
	}

	ClearQoderModelContracts("auth-b")
}

func TestQoderExecutorBuildQoderRequestBody_DoesNotSetQoderCLISessionType(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), "qwen3.7-max", qoderModelContract{})
	if got, ok := body["session_type"]; ok {
		t.Fatalf("session_type = %#v, want field omitted", got)
	}
}

func TestQoderExecutorBuildQoderRequestBody_ForwardsReasoningEffort(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`), "qwen3.7-max", qoderModelContract{IsReasoning: true})
	if got := body["reasoning_effort"]; got != "high" {
		t.Fatalf("reasoning_effort = %#v, want %q", got, "high")
	}
	parameters, _ := body["parameters"].(map[string]any)
	if got, _ := parameters["enable_thinking"].(bool); !got {
		t.Fatalf("parameters.enable_thinking = %#v, want true", parameters["enable_thinking"])
	}
	modelConfig, _ := body["model_config"].(map[string]any)
	if got, _ := modelConfig["is_reasoning"].(bool); !got {
		t.Fatalf("model_config.is_reasoning = %#v, want true", modelConfig["is_reasoning"])
	}
	extraModelConfig, _ := body["chat_context"].(map[string]any)["extra"].(map[string]any)["modelConfig"].(map[string]any)
	if got, _ := extraModelConfig["is_reasoning"].(bool); !got {
		t.Fatalf("chat_context.extra.modelConfig.is_reasoning = %#v, want true", extraModelConfig["is_reasoning"])
	}
}

func TestQoderExecutorBuildQoderRequestBody_DisablesThinkingOnNoneEffort(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none"}`), "qwen3.7-max", qoderModelContract{IsReasoning: true})
	if got := body["reasoning_effort"]; got != "none" {
		t.Fatalf("reasoning_effort = %#v, want %q", got, "none")
	}
	parameters, _ := body["parameters"].(map[string]any)
	if got, _ := parameters["enable_thinking"].(bool); got {
		t.Fatalf("parameters.enable_thinking = %#v, want false", parameters["enable_thinking"])
	}
	modelConfig, _ := body["model_config"].(map[string]any)
	if got, _ := modelConfig["is_reasoning"].(bool); got {
		t.Fatalf("model_config.is_reasoning = %#v, want false after none effort", modelConfig["is_reasoning"])
	}
	extraModelConfig, _ := body["chat_context"].(map[string]any)["extra"].(map[string]any)["modelConfig"].(map[string]any)
	if got, _ := extraModelConfig["is_reasoning"].(bool); got {
		t.Fatalf("chat_context.extra.modelConfig.is_reasoning = %#v, want false after none effort", extraModelConfig["is_reasoning"])
	}
}

func TestQoderExecutorBuildQoderRequestBody_OmitsReasoningEffortWhenAbsent(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), "qwen3.7-max", qoderModelContract{IsReasoning: true})
	if got, ok := body["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort = %#v, want field omitted", got)
	}
	parameters, _ := body["parameters"].(map[string]any)
	if got, ok := parameters["enable_thinking"]; ok {
		t.Fatalf("parameters.enable_thinking = %#v, want field omitted", got)
	}
	modelConfig, _ := body["model_config"].(map[string]any)
	if got, _ := modelConfig["is_reasoning"].(bool); !got {
		t.Fatalf("model_config.is_reasoning = %#v, want contract value true", modelConfig["is_reasoning"])
	}
}

func TestQoderExecutorExecute_LogsRequestDiagnostics(t *testing.T) {
	var logOutput bytes.Buffer
	previousLogOutput := log.StandardLogger().Out
	previousLogLevel := log.GetLevel()
	log.SetOutput(&logOutput)
	log.SetLevel(log.DebugLevel)
	defer log.SetOutput(previousLogOutput)
	defer log.SetLevel(previousLogLevel)

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"u1","name":"Qoder User","securityOauthToken":"session-token","refreshToken":"refresh-token","userType":"personal_standard"}`)),
				Request:    req,
			}, nil
		case 2:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(strings.Join([]string{
					`data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}"}`,
					`data: {"body":"[DONE]"}`,
				}, "\n"))),
				Request: req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
	}))

	e := NewQoderExecutor(&config.Config{})
	_, err := e.Execute(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{
			"auth_method":           "pat",
			"personal_access_token": "qdr_pat_token",
			"uid":                   "u1",
			"machine_id":            "m1",
		},
	}, cliproxyexecutor.Request{
		Model: "qwen3.7-max",
		Payload: []byte(`{
			"messages":[{"role":"user","content":"read the repo and update the config loader"}],
			"tools":[
				{"type":"function","function":{"name":"glob","description":"find files","parameters":{"type":"object"}}},
				{"type":"function","function":{"name":"read","description":"read file","parameters":{"type":"object"}}}
			]
		}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	logText := logOutput.String()
	if !strings.Contains(logText, "qoder executor: request diagnostics") {
		t.Fatalf("expected request diagnostics log, got: %s", logText)
	}
	for _, want := range []string{"model=qwen3.7-max", "messages=1", "tools=2", "body_bytes="} {
		if !strings.Contains(logText, want) {
			t.Fatalf("expected request diagnostics log to contain %q, got: %s", want, logText)
		}
	}
}

func TestQoderExecutorExecute_LogsUpstreamErrorDiagnostics(t *testing.T) {
	var logOutput bytes.Buffer
	previousLogOutput := log.StandardLogger().Out
	previousLogLevel := log.GetLevel()
	log.SetOutput(&logOutput)
	log.SetLevel(log.DebugLevel)
	defer log.SetOutput(previousLogOutput)
	defer log.SetLevel(previousLogLevel)

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"u1","name":"Qoder User","securityOauthToken":"session-token","refreshToken":"refresh-token","userType":"personal_standard"}`)),
				Request:    req,
			}, nil
		case 2:
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"tool context too large"}}`)),
				Request:    req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
	}))

	e := NewQoderExecutor(&config.Config{})
	_, err := e.Execute(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{
			"auth_method":           "pat",
			"personal_access_token": "qdr_pat_token",
			"uid":                   "u1",
			"machine_id":            "m1",
		},
	}, cliproxyexecutor.Request{
		Model:   "qmodel_latest",
		Payload: []byte(`{"messages":[{"role":"user","content":"read the full repo and update multiple files"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Metadata: map[string]any{
			cliproxyexecutor.RequestedModelMetadataKey: "qwen3.7-max",
		},
	})
	if err == nil {
		t.Fatal("expected upstream 500 error")
	}

	logText := logOutput.String()
	if !strings.Contains(logText, "qoder executor: upstream error diagnostics") {
		t.Fatalf("expected upstream error diagnostics log, got: %s", logText)
	}
	for _, want := range []string{"status=500", "requested_model=qwen3.7-max", "upstream_model=qmodel_latest", "body_bytes=", "tool context too large"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("expected upstream error diagnostics log to contain %q, got: %s", want, logText)
		}
	}
}

func TestQoderExecutorExecuteStream_LogsBootstrapDiagnostics(t *testing.T) {
	var logOutput bytes.Buffer
	previousLogOutput := log.StandardLogger().Out
	previousLogLevel := log.GetLevel()
	log.SetOutput(&logOutput)
	log.SetLevel(log.DebugLevel)
	defer log.SetOutput(previousLogOutput)
	defer log.SetLevel(previousLogLevel)

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"u1","name":"Qoder User","securityOauthToken":"session-token","refreshToken":"refresh-token","userType":"personal_standard"}`)),
				Request:    req,
			}, nil
		case 2:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(strings.Join([]string{
					``,
					`data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}"}`,
					`data: {"body":"[DONE]"}`,
				}, "\n"))),
				Request: req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
	}))

	e := NewQoderExecutor(&config.Config{})
	streamResult, err := e.ExecuteStream(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{
			"auth_method":           "pat",
			"personal_access_token": "qdr_pat_token",
			"uid":                   "u1",
			"machine_id":            "m1",
		},
	}, cliproxyexecutor.Request{
		Model:   "qmodel_latest",
		Payload: []byte(`{"messages":[{"role":"user","content":"read the full repo"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Metadata: map[string]any{
			cliproxyexecutor.RequestedModelMetadataKey: "qwen3.7-max",
		},
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream chunk error: %v", chunk.Err)
		}
	}

	logText := logOutput.String()
	for _, want := range []string{
		"qoder executor: stream bootstrap diagnostics stage=stream_loop_exit",
		"ctx_err=none",
		"scanner_err=none",
		"requested_model=qwen3.7-max",
		"upstream_model=qmodel_latest",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("expected stream bootstrap diagnostics log to contain %q, got: %s", want, logText)
		}
	}
}

func TestQoderExecutorExecute_NonStreamUsesStreamTransportSemantics(t *testing.T) {
	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			// Browser device token skips jobToken; first call is model list.
			encodedResponse := customBase64Encode([]byte(`{"chat":[{"key":"qwen3.7-max","display_name":"Qwen3.7-Max"}]}`))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"body":"` + encodedResponse + `"}`)),
				Request:    req,
			}, nil
		case 2:
			if got := req.Header.Get("Accept"); got != "text/event-stream" {
				t.Fatalf("Accept = %q, want %q", got, "text/event-stream")
			}
			if got := req.Header.Get("Cache-Control"); got != "no-cache" {
				t.Fatalf("Cache-Control = %q, want %q", got, "no-cache")
			}
			parts := strings.Split(req.Header.Get("Authorization"), ".")
			if len(parts) != 3 {
				t.Fatalf("Authorization format = %q, want Bearer COSY payload.signature", req.Header.Get("Authorization"))
			}
			payloadJSON, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(parts[1], "Bearer COSY."))
			if err != nil {
				t.Fatalf("DecodeString(payload) error = %v", err)
			}
			if got := gjson.GetBytes(payloadJSON, "ideVersion").String(); got != "" {
				t.Fatalf("ideVersion = %q, want empty string", got)
			}
			encodedBody, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("ReadAll(req.Body) error = %v", err)
			}
			decodedBody := decodeQoderBodyForTest(t, string(encodedBody))
			if got := gjson.GetBytes(decodedBody, "stream").Bool(); !got {
				t.Fatalf("stream = %v, want true for non-stream Execute transport", got)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("data: {\"body\":\"{\\\"choices\\\":[{\\\"delta\\\":{\\\"content\\\":\\\"ok\\\"},\\\"finish_reason\\\":\\\"stop\\\"}]}\"}\n\ndata: [DONE]\n")),
				Request:    req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s", requestCount, req.URL.String())
			return nil, nil
		}
	}))

	e := NewQoderExecutor(&config.Config{})
	_, err := e.Execute(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{
			"login_method": "browser",
			"access_token": "token",
			"uid":          "u1",
			"machine_id":   "m1",
		},
	}, cliproxyexecutor.Request{
		Model:   "qwen3.7-max",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
}

func TestQoderExecutorBuildQoderRequestBody_CopiesIncomingTools(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"get_weather","description":"Get weather"}}]}`), "qwen3.7-max", qoderModelContract{})
	if got := gjson.GetBytes(mustMarshalJSON(t, body), "tools.0.function.name").String(); got != "get_weather" {
		t.Fatalf("tools[0].function.name = %q, want %q", got, "get_weather")
	}
}

func TestQoderExecutorBuildQoderRequestBody_DefaultsToolsToEmptyArray(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "tools").Type.String(); got != "JSON" {
		t.Fatalf("tools type = %q, want JSON array", got)
	}
	if got := gjson.GetBytes(data, "tools.#").Int(); got != 0 {
		t.Fatalf("tools length = %d, want %d", got, 0)
	}
}

func TestQoderExecutorBuildQoderRequestBody_ReusesSessionIdentifiersFromMetadataUserID(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"metadata":{"user_id":"{\"session_id\":\"trae-session-1\"}"},"messages":[{"role":"user","content":"hi"}]}`)
	first := mustMarshalJSON(t, e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{}))
	second := mustMarshalJSON(t, e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{}))
	firstSessionID := gjson.GetBytes(first, "session_id").String()
	secondSessionID := gjson.GetBytes(second, "session_id").String()
	if firstSessionID == "" || secondSessionID == "" {
		t.Fatalf("session_id must be populated, got %q and %q", firstSessionID, secondSessionID)
	}
	if firstSessionID != secondSessionID {
		t.Fatalf("session_id = %q then %q, want stable value for same incoming session", firstSessionID, secondSessionID)
	}
	firstChatRecordID := gjson.GetBytes(first, "chat_record_id").String()
	secondChatRecordID := gjson.GetBytes(second, "chat_record_id").String()
	if firstChatRecordID == "" || secondChatRecordID == "" {
		t.Fatalf("chat_record_id must be populated, got %q and %q", firstChatRecordID, secondChatRecordID)
	}
	if firstChatRecordID != secondChatRecordID {
		t.Fatalf("chat_record_id = %q then %q, want stable value for same incoming session", firstChatRecordID, secondChatRecordID)
	}
}

func TestQoderExecutorBuildQoderRequestBody_SetsBusinessNameFromPrompt(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	prompt := "123456789012345678901234567890EXTRA"
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"`+prompt+`"}]}`), "qwen3.7-max", qoderModelContract{})
	if got := gjson.GetBytes(mustMarshalJSON(t, body), "business.name").String(); got != "123456789012345678901234567890" {
		t.Fatalf("business.name = %q, want %q", got, "123456789012345678901234567890")
	}
}

func TestQoderExecutorBuildQoderRequestBody_PreservesConversationTurns(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.#").Int(); got != 3 {
		t.Fatalf("messages count = %d, want %d", got, 3)
	}
	if got := gjson.GetBytes(data, "messages.0.contents.0.text").String(); got != "first" {
		t.Fatalf("messages[0] text = %q, want %q", got, "first")
	}
	if got := gjson.GetBytes(data, "messages.1.content").String(); got != "reply" {
		t.Fatalf("messages[1].content = %q, want %q", got, "reply")
	}
	if got := gjson.GetBytes(data, "messages.2.contents.0.text").String(); got != "second" {
		t.Fatalf("messages[2] text = %q, want %q", got, "second")
	}
}

func TestQoderExecutorBuildQoderRequestBody_LastUserUsesLatestUserTurn(t *testing.T) {
	// Baseline: when the latest user message carries text, chat_context.text.text
	// must reflect that latest turn, not any earlier one.
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[{"role":"user","content":"first question"},{"role":"assistant","content":"first answer"},{"role":"user","content":"second question"}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "chat_context.text.text").String(); got != "second question" {
		t.Fatalf("chat_context.text.text = %q, want the latest user turn %q", got, "second question")
	}
}

func TestQoderExecutorBuildQoderRequestBody_LastUserNoFallbackForTextOnly(t *testing.T) {
	// Text-only conversations must NOT fall back to an earlier user message when
	// the latest user turn is empty: reviving an old prompt via
	// chat_context.text.text makes upstream re-answer it (the "repeats the first
	// question" symptom on text-only models like glm).
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[{"role":"user","content":"first question"},{"role":"assistant","content":"first answer"},{"role":"user","content":""}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	got := gjson.GetBytes(data, "chat_context.text.text").String()
	if got == "first question" {
		t.Fatalf("chat_context.text.text = %q: lastUser fell back to an earlier user turn in a text-only conversation; want no fallback", got)
	}
}

func TestQoderExecutorBuildQoderRequestBody_LastUserFallsBackForImageTurn(t *testing.T) {
	// Vision-carrying fallback: the latest turn is an empty continuation, but an
	// earlier user turn holds the image reference. chat_context.text.text must keep
	// that reference so upstream can still see the image.
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}},{"type":"text","text":"describe this"}]},{"role":"assistant","content":"it shows a cat"},{"role":"user","content":""}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	got := gjson.GetBytes(data, "chat_context.text.text").String()
	if !strings.Contains(got, "[image] data:image/png;base64,QUJD") {
		t.Fatalf("chat_context.text.text = %q, want it to retain the image reference from the most recent non-empty user turn", got)
	}
}

func TestQoderExecutorBuildQoderRequestBody_NormalizesArrayUserContent(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello"},{"type":"text","text":"world"}]}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	want := "hello\n\nworld"
	if got := gjson.GetBytes(data, "chat_context.text.text").String(); got != want {
		t.Fatalf("chat_context.text.text = %q, want %q", got, want)
	}
	if got := gjson.GetBytes(data, "messages.0.contents.0.text").String(); got != want {
		t.Fatalf("messages[0].contents[0].text = %q, want %q", got, want)
	}
}

func TestQoderExecutorBuildQoderRequestBody_PreservesAssistantReasoningContent(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[{"role":"user","content":"question"},{"role":"assistant","content":"answer","reasoning_content":"  deep thought  "},{"role":"assistant","content":"plain"}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.1.reasoning_content").String(); got != "deep thought" {
		t.Fatalf("messages[1].reasoning_content = %q, want %q", got, "deep thought")
	}
	if gjson.GetBytes(data, "messages.2.reasoning_content").Exists() {
		t.Fatalf("messages[2].reasoning_content exists, want the field omitted for assistant turns without reasoning")
	}
}

func TestQoderExecutorBuildQoderRequestBody_PreservesReasoningOnToolCallAssistant(t *testing.T) {
	// Thinking-mode upstreams reject follow-up requests whose tool-call
	// assistant turns lost reasoning_content, so the rebuild must keep it
	// alongside the preserved tool_calls.
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[{"role":"user","content":"list files"},{"role":"assistant","content":"","tool_calls":[{"id":"call_reasoning_keep","type":"function","function":{"name":"ls","arguments":"{}"}}],"reasoning_content":"need to inspect"},{"role":"tool","tool_call_id":"call_reasoning_keep","name":"ls","content":"a.txt"}],"tools":[{"type":"function","function":{"name":"ls"}}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.1.reasoning_content").String(); got != "need to inspect" {
		t.Fatalf("messages[1].reasoning_content = %q, want %q", got, "need to inspect")
	}
	if got := gjson.GetBytes(data, "messages.1.tool_calls.0.id").String(); got != "call_reasoning_keep" {
		t.Fatalf("messages[1].tool_calls[0].id = %q, want %q", got, "call_reasoning_keep")
	}
}

func TestQoderExecutorRestoreReasoningContent_BackfillsFromCache(t *testing.T) {
	internalcache.StoreOpenAICompatReasoningTurn("", "cached reasoning", []string{"call_replay_backfill"}, "")
	payload := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"","tool_calls":[{"id":"call_replay_backfill","type":"function","function":{"name":"ls","arguments":"{}"}}]}]}`)
	restored := qoderRestoreReasoningContent(context.Background(), payload)
	if got := gjson.GetBytes(restored, "messages.1.reasoning_content").String(); got != "cached reasoning" {
		t.Fatalf("restored messages[1].reasoning_content = %q, want %q", got, "cached reasoning")
	}

	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody(restored, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.1.reasoning_content").String(); got != "cached reasoning" {
		t.Fatalf("rebuilt messages[1].reasoning_content = %q, want %q", got, "cached reasoning")
	}
}

func TestQoderExecutorBuildQoderRequestBody_DowngradesAssistantToolCallsWhenToolsDisabled(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	got := gjson.GetBytes(data, "messages.0.content").String()
	if !strings.HasPrefix(got, "Tool calls:\n[") {
		t.Fatalf("messages[0].content = %q, want Tool calls summary prefix", got)
	}
	if !strings.Contains(got, `"name":"get_weather"`) {
		t.Fatalf("messages[0].content = %q, want tool name included", got)
	}
	if !strings.Contains(got, `"arguments":"{\"city\":\"Paris\"}"`) {
		t.Fatalf("messages[0].content = %q, want tool arguments included", got)
	}
	if got := gjson.GetBytes(data, "messages.0.tool_calls").Exists(); got {
		t.Fatal("expected messages[0].tool_calls omitted when request tools are disabled")
	}
}

func TestQoderExecutorBuildQoderRequestBody_RendersToolResultAsUserWhenToolsDisabled(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"tool","name":"get_weather","tool_call_id":"call_1","content":"sunny"}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	want := "Tool result (get_weather) [call_1]:\nsunny"
	if got := gjson.GetBytes(data, "messages.0.role").String(); got != "user" {
		t.Fatalf("messages[0].role = %q, want %q", got, "user")
	}
	if got := gjson.GetBytes(data, "messages.0.contents.0.text").String(); got != want {
		t.Fatalf("messages[0].contents[0].text = %q, want %q", got, want)
	}
}

func TestQoderExecutorBuildQoderRequestBody_LastUserIgnoresTrailingToolResults(t *testing.T) {
	// Agentic tool loop: the conversation ends with tool result turns. The
	// current prompt must remain the user question that opened the loop —
	// tool results are role:"tool", so the last-user lookup skips them
	// naturally without any empty-text fallback.
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[{"role":"user","content":"first question"},{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},{"role":"tool","name":"get_weather","tool_call_id":"call_1","content":"sunny"},{"role":"assistant","tool_calls":[{"id":"call_2","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","name":"read","tool_call_id":"call_2","content":"file body"}],"tools":[{"type":"function","function":{"name":"get_weather"}},{"type":"function","function":{"name":"read"}}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "chat_context.text.text").String(); got != "first question" {
		t.Fatalf("chat_context.text.text = %q, want the question that opened the tool loop %q", got, "first question")
	}
	if got := gjson.GetBytes(data, "business.name").String(); got != "first question" {
		t.Fatalf("business.name = %q, want %q", got, "first question")
	}
}

func TestQoderExecutorBuildQoderRequestBody_SkipsEmptyToolResult(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"},{"role":"tool","name":"get_weather","tool_call_id":"call_1","content":""}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.#").Int(); got != 1 {
		t.Fatalf("messages count = %d, want %d (empty tool result must be skipped)", got, 1)
	}
	if got := gjson.GetBytes(data, "messages.0.contents.0.text").String(); got != "hi" {
		t.Fatalf("messages[0] text = %q, want %q", got, "hi")
	}
}

func TestQoderExecutorBuildQoderRequestBody_SkipsEmptyToolResultWhenToolsEnabled(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":"hi"},{"role":"tool","name":"get_weather","tool_call_id":"call_1","content":""}],"tools":[{"type":"function","function":{"name":"get_weather"}}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.#").Int(); got != 1 {
		t.Fatalf("messages count = %d, want %d (empty tool result must be skipped even when tools are enabled)", got, 1)
	}
}

func TestQoderExecutorBuildQoderRequestBody_SummarizesUnresolvedToolCallsWhenToolsEnabled(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},{"role":"user","content":"continue"}],"tools":[{"type":"function","function":{"name":"get_weather"}}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	want := "Previously planned but unexecuted tool calls: get_weather."
	if got := gjson.GetBytes(data, "messages.0.content").String(); got != want {
		t.Fatalf("messages[0].content = %q, want %q", got, want)
	}
	if got := gjson.GetBytes(data, "messages.0.tool_calls").Exists(); got {
		t.Fatal("expected unresolved assistant tool_calls to be summarized instead of preserved")
	}
}

func TestQoderExecutorBuildQoderRequestBody_ParsesResolvedToolCallsFromAssistantText(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"assistant","content":"Tool calls:\n[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"Paris\\\"}\"}}]"},{"role":"tool","name":"get_weather","tool_call_id":"call_1","content":"sunny"}],"tools":[{"type":"function","function":{"name":"get_weather"}}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.0.content").String(); got != "" {
		t.Fatalf("messages[0].content = %q, want empty after structured tool_call extraction", got)
	}
	if got := gjson.GetBytes(data, "messages.0.tool_calls.0.function.name").String(); got != "get_weather" {
		t.Fatalf("messages[0].tool_calls[0].function.name = %q, want %q", got, "get_weather")
	}
	if got := gjson.GetBytes(data, "messages.1.role").String(); got != "tool" {
		t.Fatalf("messages[1].role = %q, want %q", got, "tool")
	}
}

func TestQoderExecutorBuildQoderRequestBody_SummarizesUnresolvedToolCallsFromAssistantText(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"assistant","content":"Tool calls:\n[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{}\"}}]"},{"role":"user","content":"continue"}],"tools":[{"type":"function","function":{"name":"get_weather"}}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	want := "Previously planned but unexecuted tool calls: get_weather."
	if got := gjson.GetBytes(data, "messages.0.content").String(); got != want {
		t.Fatalf("messages[0].content = %q, want %q", got, want)
	}
	if got := gjson.GetBytes(data, "messages.0.tool_calls").Exists(); got {
		t.Fatal("expected unresolved text tool calls to be summarized instead of preserved")
	}
}

func TestQoderExecutorBuildQoderRequestBody_NormalizesStructuredToolCallArguments(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":{"city":"Paris"}}}]},{"role":"tool","name":"get_weather","tool_call_id":"call_1","content":"sunny"}],"tools":[{"type":"function","function":{"name":"get_weather"}}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	if got := gjson.GetBytes(data, "messages.0.tool_calls.0.function.arguments").Raw; got != `"{\"city\":\"Paris\"}"` {
		t.Fatalf("messages[0].tool_calls[0].function.arguments raw = %s, want JSON string form", got)
	}
}

func TestQoderExecutorBuildQoderRequestBody_NormalizesImageContentParts(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	body := e.buildQoderRequestBody([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`), "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)
	want := "look\n\n[image] https://example.com/a.png"
	if got := gjson.GetBytes(data, "messages.0.contents.0.text").String(); got != want {
		t.Fatalf("messages[0].contents[0].text = %q, want %q", got, want)
	}
}

func TestQoderCreds_DecodesEscapedAccessToken(t *testing.T) {
	auth := &cliproxyauth.Auth{
		Metadata: map[string]any{
			"access_token": "abc%40def%2Bghi%25jkl",
			"uid":          "u1",
			"machine_id":   "m1",
		},
	}
	creds := qoderCreds(auth)
	if creds.accessToken != "abc@def+ghi%jkl" {
		t.Fatalf("accessToken = %q, want %q", creds.accessToken, "abc@def+ghi%jkl")
	}
}

func TestQoderCreds_UsesPATTokenMetadata(t *testing.T) {
	auth := &cliproxyauth.Auth{
		Metadata: map[string]any{
			"auth_method":           "pat",
			"personal_access_token": "qdr_pat_token",
			"uid":                   "u1",
			"machine_id":            "m1",
		},
	}
	creds := qoderCreds(auth)
	if creds.accessToken != "qdr_pat_token" {
		t.Fatalf("accessToken = %q, want %q", creds.accessToken, "qdr_pat_token")
	}
}

func TestQoderParseSSEToCompletion_PreservesUsage(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	sse := strings.Join([]string{
		`data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}"}`,
		`data: {"body":"{\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7,\"total_tokens\":18}}"}`,
		`data: {"body":"[DONE]"}`,
	}, "\n")
	out, err := e.parseQoderSSEToCompletion([]byte(sse), "qwen3.7-max")
	if err != nil {
		t.Fatalf("parseQoderSSEToCompletion error: %v", err)
	}
	if got := gjson.GetBytes(out, "choices.0.message.content").String(); got != "hello" {
		t.Fatalf("content = %q, want %q", got, "hello")
	}
	if got := gjson.GetBytes(out, "usage.prompt_tokens").Int(); got != 11 {
		t.Fatalf("usage.prompt_tokens = %d, want %d", got, 11)
	}
	if got := gjson.GetBytes(out, "usage.completion_tokens").Int(); got != 7 {
		t.Fatalf("usage.completion_tokens = %d, want %d", got, 7)
	}
	if got := gjson.GetBytes(out, "usage.total_tokens").Int(); got != 18 {
		t.Fatalf("usage.total_tokens = %d, want %d", got, 18)
	}
}

func TestQoderParseSSEToCompletion_PreservesUsageOnlyChunk(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	sse := strings.Join([]string{
		`data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}"}`,
		`data: {"body":"{\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}"}`,
		`data: {"body":"[DONE]"}`,
	}, "\n")
	out, err := e.parseQoderSSEToCompletion([]byte(sse), "qwen3.7-max")
	if err != nil {
		t.Fatalf("parseQoderSSEToCompletion error: %v", err)
	}
	if got := gjson.GetBytes(out, "usage.total_tokens").Int(); got != 5 {
		t.Fatalf("usage.total_tokens = %d, want %d, body=%s", got, 5, string(out))
	}
}

func TestQoderExtractOpenAIChunkFromSSE_KeepsUsageOnlyChunk(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	line := []byte(`data: {"body":"{\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1,\"total_tokens\":5}}"}`)
	chunk, err := e.extractOpenAIChunkFromSSE(line, "qwen3.7-max")
	if err != nil {
		t.Fatalf("extractOpenAIChunkFromSSE error: %v", err)
	}
	if chunk == nil {
		t.Fatal("expected usage-only chunk to be preserved")
	}
	if got := gjson.GetBytes(chunk, "usage.prompt_tokens").Int(); got != 4 {
		t.Fatalf("usage.prompt_tokens = %d, want %d, chunk=%s", got, 4, string(chunk))
	}
	if got := gjson.GetBytes(chunk, "model").String(); got != "qwen3.7-max" {
		t.Fatalf("model = %q, want %q", got, "qwen3.7-max")
	}
}

func TestQoderExtractOpenAIChunkFromSSE_SurfacesWrapperError(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	line := []byte(`data:{"body":"{\"code\":\"invalid_request_error\",\"message\":\"Failed to route request\",\"details\":\"no model available after scoring\"}","statusCodeValue":400,"statusCode":"BAD_REQUEST"}`)
	chunk, err := e.extractOpenAIChunkFromSSE(line, "cmodel")
	if chunk != nil {
		t.Fatalf("expected nil chunk, got %s", string(chunk))
	}
	var se statusErr
	if !errors.As(err, &se) {
		t.Fatalf("error type = %T (%v), want statusErr", err, err)
	}
	if se.StatusCode() != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", se.StatusCode(), http.StatusBadRequest)
	}
	if !strings.Contains(se.Error(), "Failed to route request") {
		t.Fatalf("error = %q, want route failure message", se.Error())
	}
	if !strings.Contains(se.Error(), "no model available after scoring") {
		t.Fatalf("error = %q, want details", se.Error())
	}
}

func TestQoderParseSSEToCompletion_SurfacesWrapperError(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	sse := `data:{"body":"{\"code\":\"invalid_request_error\",\"message\":\"Failed to route request\",\"details\":\"no model available after scoring\"}","statusCodeValue":400,"statusCode":"BAD_REQUEST"}`
	out, err := e.parseQoderSSEToCompletion([]byte(sse), "cmodel")
	if out != nil {
		t.Fatalf("expected nil completion, got %s", string(out))
	}
	var se statusErr
	if !errors.As(err, &se) {
		t.Fatalf("error type = %T (%v), want statusErr", err, err)
	}
	if se.StatusCode() != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", se.StatusCode(), http.StatusBadRequest)
	}
}

func TestQoderExecutorExecute_PublishesUsageFromSSE(t *testing.T) {
	plugin := &captureQoderUsagePlugin{records: make(chan usage.Record, 8)}
	usage.RegisterPlugin(plugin)

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		// Browser device token skips jobToken; first call is chat SSE.
		if requestCount != 1 {
			t.Fatalf("unexpected request %d: %s", requestCount, req.URL.String())
			return nil, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}"}`,
				`data: {"body":"{\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":3,\"total_tokens\":12}}"}`,
				`data: {"body":"[DONE]"}`,
			}, "\n"))),
			Request: req,
		}, nil
	}))

	e := NewQoderExecutor(&config.Config{})
	_, err := e.Execute(ctx, &cliproxyauth.Auth{
		ID:       "qoder-usage-auth.json",
		Provider: "qoder",
		Metadata: map[string]any{
			"login_method": "browser",
			"access_token": "token",
			"uid":          "u1",
			"machine_id":   "m1",
		},
	}, cliproxyexecutor.Request{
		Model:   "qwen3.7-max",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	record := waitForQoderUsageRecord(t, plugin.records, "qwen3.7-max")
	if record.Detail.InputTokens != 9 {
		t.Fatalf("InputTokens = %d, want %d", record.Detail.InputTokens, 9)
	}
	if record.Detail.OutputTokens != 3 {
		t.Fatalf("OutputTokens = %d, want %d", record.Detail.OutputTokens, 3)
	}
	if record.Detail.TotalTokens != 12 {
		t.Fatalf("TotalTokens = %d, want %d", record.Detail.TotalTokens, 12)
	}
}

func TestQoderExecutorExecuteStream_PublishesUsageFromSSE(t *testing.T) {
	plugin := &captureQoderUsagePlugin{records: make(chan usage.Record, 8)}
	usage.RegisterPlugin(plugin)

	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"u1","name":"Qoder User","securityOauthToken":"session-token","refreshToken":"refresh-token","userType":"personal_standard"}`)),
				Request:    req,
			}, nil
		case 2:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(strings.Join([]string{
					`data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}"}`,
					`data: {"body":"{\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":4,\"total_tokens\":10}}"}`,
					`data: {"body":"[DONE]"}`,
				}, "\n"))),
				Request: req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
	}))

	e := NewQoderExecutor(&config.Config{})
	streamResult, err := e.ExecuteStream(ctx, &cliproxyauth.Auth{
		ID:       "qoder-stream-auth.json",
		Provider: "qoder",
		Metadata: map[string]any{
			"auth_method":           "pat",
			"personal_access_token": "qdr_pat_token",
			"uid":                   "u1",
			"machine_id":            "m1",
		},
	}, cliproxyexecutor.Request{
		Model:   "qmodel_latest",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream chunk error: %v", chunk.Err)
		}
	}

	record := waitForQoderUsageRecord(t, plugin.records, "qmodel_latest")
	if record.Detail.InputTokens != 6 {
		t.Fatalf("InputTokens = %d, want %d", record.Detail.InputTokens, 6)
	}
	if record.Detail.OutputTokens != 4 {
		t.Fatalf("OutputTokens = %d, want %d", record.Detail.OutputTokens, 4)
	}
	if record.Detail.TotalTokens != 10 {
		t.Fatalf("TotalTokens = %d, want %d", record.Detail.TotalTokens, 10)
	}
}

func TestQoderExecutorExecuteStream_SynthesizesFinishReasonOnCleanEOF(t *testing.T) {
	// When the upstream ends the stream cleanly (200 OK, EOF) without ever
	// emitting a finish_reason, the executor synthesizes a terminal chunk
	// with finish_reason="stop" before sending [DONE]. This prevents clients
	// from seeing a truncated answer with no termination signal.
	requestCount := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", qoderRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		switch requestCount {
		case 1:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"u1","name":"Qoder User","securityOauthToken":"session-token","refreshToken":"refresh-token","userType":"personal_standard"}`)),
				Request:    req,
			}, nil
		case 2:
			// Upstream sends content but NO finish_reason, then EOF.
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(strings.Join([]string{
					``,
					`data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}"}`,
					`data: {"body":"{\"choices\":[{\"delta\":{\"content\":\" world\"}}]}"}`,
					// No finish_reason chunk — upstream ended cleanly.
				}, "\n"))),
				Request: req,
			}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requestCount, req.Method, req.URL.String())
			return nil, nil
		}
	}))

	e := NewQoderExecutor(&config.Config{})
	streamResult, err := e.ExecuteStream(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{
			"auth_method":           "pat",
			"personal_access_token": "qdr_pat_token",
			"uid":                   "u1",
			"machine_id":            "m1",
		},
	}, cliproxyexecutor.Request{
		Model:   "qmodel_latest",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	var chunks []string
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream chunk error: %v", chunk.Err)
		}
		chunks = append(chunks, string(chunk.Payload))
	}

	// Verify that a synthetic finish_reason chunk was emitted.
	// The synthetic chunk should have finish_reason="stop".
	foundSynthetic := false
	for _, c := range chunks {
		if strings.Contains(c, `"finish_reason":"stop"`) {
			foundSynthetic = true
			break
		}
	}
	if !foundSynthetic {
		t.Fatalf("expected synthetic finish_reason chunk, got chunks: %v", chunks)
	}
}

type captureQoderUsagePlugin struct {
	records chan usage.Record
}

func (p *captureQoderUsagePlugin) HandleUsage(_ context.Context, record usage.Record) {
	if p == nil {
		return
	}
	select {
	case p.records <- record:
	default:
	}
}

func waitForQoderUsageRecord(t *testing.T, records <-chan usage.Record, model string) usage.Record {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case record := <-records:
			if record.Provider == "qoder" && record.Model == model {
				return record
			}
		case <-timeout:
			t.Fatalf("timed out waiting for qoder usage record for model %q", model)
		}
	}
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return data
}

func decodeQoderBodyForTest(t *testing.T, encoded string) []byte {
	t.Helper()
	stdAlphabetIndex := make(map[rune]rune, len(qoder.CustomAlphabet)+1)
	for i, c := range qoder.CustomAlphabet {
		stdAlphabetIndex[c] = rune(qoder.StdAlphabet[i])
	}
	stdAlphabetIndex[qoder.CustomPad] = '='

	var stdBuilder strings.Builder
	for _, c := range encoded {
		mapped, ok := stdAlphabetIndex[c]
		if !ok {
			t.Fatalf("unexpected encoded char %q", c)
		}
		stdBuilder.WriteRune(mapped)
	}
	std := stdBuilder.String()
	n := len(std)
	a := n / 3
	rearranged := std[n-a:] + std[a:n-a] + std[:a]
	decoded, err := base64.StdEncoding.DecodeString(rearranged)
	if err != nil {
		t.Fatalf("DecodeString() error = %v", err)
	}
	return decoded
}

func qoderTestChunk(content string) []byte {
	payload, err := json.Marshal(map[string]any{
		"choices": []any{
			map[string]any{
				"delta": map[string]any{
					"content": content,
				},
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return payload
}

func TestQoderThinkingCleanerPreservesMarkdownBackticks(t *testing.T) {
	tests := []struct {
		name string
		text string
	}{
		{
			name: "fenced code only",
			text: "```go\nfmt.Println(1)\n```",
		},
		{
			name: "inline code starts first chunk",
			text: "`foo` is the command",
		},
		{
			name: "fenced code with lowercase explanation",
			text: "```go\nfmt.Println(1)\n```\nthis returns the result",
		},
		{
			name: "inline code ends chunk",
			text: "Use `foo`",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleaner := newQoderThinkingCleaner()
			chunk, reasoning := cleaner.clean(qoderTestChunk(tt.text))
			if reasoning != "" {
				t.Fatalf("reasoning = %q, want empty", reasoning)
			}
			if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != tt.text {
				t.Fatalf("content = %q, want %q", got, tt.text)
			}
			if flushed := cleaner.flushChunks(); len(flushed) != 0 {
				t.Fatalf("flushChunks() len = %d, want 0", len(flushed))
			}
		})
	}
}

func TestQoderThinkingCleanerPreservesLaterFenceChunk(t *testing.T) {
	cleaner := newQoderThinkingCleaner()
	first, reasoning := cleaner.clean(qoderTestChunk("Here is code:\n"))
	if reasoning != "" {
		t.Fatalf("first reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "Here is code:\n" {
		t.Fatalf("first content = %q", got)
	}

	second, reasoning := cleaner.clean(qoderTestChunk("```go\nfmt.Println(1)\n```"))
	if reasoning != "" {
		t.Fatalf("second reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != "```go\nfmt.Println(1)\n```" {
		t.Fatalf("second content = %q", got)
	}
}

func TestQoderThinkingCleanerPassesThroughMidContentThinkMarker(t *testing.T) {
	// A <think> marker that follows visible content is answer text (e.g. the
	// model discussing the tag itself), not a leaked thinking block. It must
	// pass through verbatim instead of swallowing the rest of the answer.
	cleaner := newQoderThinkingCleaner()
	first, reasoning := cleaner.clean(qoderTestChunk("prefix<think>reasoning step"))
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "prefix<think>reasoning step" {
		t.Fatalf("first content = %q, want verbatim", got)
	}
	if reasoning != "" {
		t.Fatalf("first reasoning = %q, want empty", reasoning)
	}

	second, reasoning := cleaner.clean(qoderTestChunk(" more</think>suffix"))
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != " more</think>suffix" {
		t.Fatalf("second content = %q, want verbatim", got)
	}
	if reasoning != "" {
		t.Fatalf("second reasoning = %q, want empty", reasoning)
	}
}

func TestQoderThinkingCleanerDetectsSplitThinkStartTag(t *testing.T) {
	cleaner := newQoderThinkingCleaner()
	first, reasoning := cleaner.clean(qoderTestChunk("<thi"))
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "" {
		t.Fatalf("first content = %q, want empty", got)
	}
	if reasoning != "" {
		t.Fatalf("first reasoning = %q, want empty", reasoning)
	}

	second, reasoning := cleaner.clean(qoderTestChunk("nk>hidden reasoning</think>visible"))
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != "visible" {
		t.Fatalf("second content = %q, want visible", got)
	}
	if reasoning != "hidden reasoning" {
		t.Fatalf("second reasoning = %q, want hidden reasoning", reasoning)
	}
}

func TestQoderThinkingCleanerFlushesPartialThinkPrefixAtEOF(t *testing.T) {
	// A partial "<thi" following non-whitespace text is ordinary answer
	// text, not a marker candidate. It is emitted verbatim in the same
	// chunk and nothing is buffered for flush.
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("literal <thi"))
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "literal <thi" {
		t.Fatalf("content = %q, want verbatim", got)
	}
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}

	flushed := cleaner.flushChunks()
	if len(flushed) != 0 {
		t.Fatalf("len(flushed) = %d, want 0 (no buffering needed)", len(flushed))
	}
}

func TestQoderMergeReasoningContentAppendsExistingDelta(t *testing.T) {
	chunk := []byte(`{"choices":[{"delta":{"content":"<think>leaked</think>","reasoning_content":"native"}}]}`)
	cleaner := newQoderThinkingCleaner()
	cleaned, reasoning := cleaner.clean(chunk)
	merged := qoderMergeReasoningContent(cleaned, reasoning)
	if got := gjson.GetBytes(merged, "choices.0.delta.content").String(); got != "" {
		t.Fatalf("content = %q, want empty", got)
	}
	if got := gjson.GetBytes(merged, "choices.0.delta.reasoning_content").String(); got != "nativeleaked" {
		t.Fatalf("reasoning_content = %q, want nativeleaked", got)
	}
}

func TestQoderThinkingCleanerDetectsSplitThinkEndTag(t *testing.T) {
	cleaner := newQoderThinkingCleaner()
	first, reasoning := cleaner.clean(qoderTestChunk("<think>hidden</thi"))
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "" {
		t.Fatalf("first content = %q, want empty", got)
	}
	if reasoning != "hidden" {
		t.Fatalf("first reasoning = %q, want hidden", reasoning)
	}

	second, reasoning := cleaner.clean(qoderTestChunk("nk>visible"))
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != "visible" {
		t.Fatalf("second content = %q, want visible", got)
	}
	if reasoning != "" {
		t.Fatalf("second reasoning = %q, want empty", reasoning)
	}
}

func TestQoderThinkingCleanerFlushesPartialThinkEndAtEOFAsReasoning(t *testing.T) {
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("<think>hidden</thi"))
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "" {
		t.Fatalf("content = %q, want empty", got)
	}
	if reasoning != "hidden" {
		t.Fatalf("reasoning = %q, want hidden", reasoning)
	}

	flushed := cleaner.flushReasoning()
	if len(flushed) != 1 {
		t.Fatalf("len(flushed) = %d, want 1", len(flushed))
	}
	if got := gjson.GetBytes(flushed[0], "choices.0.delta.reasoning_content").String(); got != "</thi" {
		t.Fatalf("flushed reasoning = %q, want </thi", got)
	}
}

func TestQoderThinkingCleanerFlushesPartialOrphanCloserAtEOF(t *testing.T) {
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("literal </thi"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "literal " {
		t.Fatalf("content = %q, want literal prefix", got)
	}

	flushed := cleaner.flushChunks()
	if len(flushed) != 1 {
		t.Fatalf("len(flushed) = %d, want 1", len(flushed))
	}
	if got := gjson.GetBytes(flushed[0], "choices.0.delta.content").String(); got != "</thi" {
		t.Fatalf("flushed content = %q, want </thi", got)
	}
}

func TestQoderThinkingCleanerPreservesLeadingBacktick(t *testing.T) {
	// glm legitimately starts visible content with a backtick when discussing
	// markup (e.g. "` 字段" meaning "the ` field"). The orphan-backtick strip
	// was removed because it cleared the first chunk and let later closers leak.
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("` 字段，空或不设置表示显示所有模型"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "` 字段，空或不设置表示显示所有模型" {
		t.Fatalf("content = %q, want leading backtick preserved", got)
	}
}

func TestQoderThinkingCleanerStripsThinkBlockPreservesBacktick(t *testing.T) {
	// A backtick following a stripped think block is legitimate visible content.
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("<think>secret</think>` 格式，而不是 JSON 字符串。"))
	if reasoning != "secret" {
		t.Fatalf("reasoning = %q, want secret", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "` 格式，而不是 JSON 字符串。" {
		t.Fatalf("content = %q, want think block stripped but backtick preserved", got)
	}
}

func TestQoderThinkingCleanerStripsLeadingStrayThinkClose(t *testing.T) {
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("\n</think>\n\n` 标签的内容会被过滤掉。"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "` 标签的内容会被过滤掉。" {
		t.Fatalf("content = %q, want stray think closer stripped but backtick preserved", got)
	}
}

func TestQoderThinkingCleanerKeepsAllBackticks(t *testing.T) {
	cleaner := newQoderThinkingCleaner()
	first, _ := cleaner.clean(qoderTestChunk("` kept"))
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "` kept" {
		t.Fatalf("first content = %q, want backtick preserved", got)
	}
	second, reasoning := cleaner.clean(qoderTestChunk("` also kept"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != "` also kept" {
		t.Fatalf("second content = %q, want backtick preserved", got)
	}
}

func TestQoderThinkingCleanerKeepsNormalInlineCode(t *testing.T) {
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("Use `foo` to run"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "Use `foo` to run" {
		t.Fatalf("content = %q, want unchanged", got)
	}
}

func TestQoderThinkingCleanerPreservesLeadingWhitespace(t *testing.T) {
	// Regression: qoderStripLeadingThinkArtifacts must not strip legitimate
	// leading whitespace when no stray closer is present.
	cases := []struct {
		name  string
		input string
	}{
		{"indented", "  answer"},
		{"newline_prefix", "\nHello"},
		{"code_block", "\n```go\ncode\n```"},
		{"tab_indent", "\tindented"},
		{"mixed_whitespace", " \n  content"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cleaner := newQoderThinkingCleaner()
			chunk, reasoning := cleaner.clean(qoderTestChunk(tc.input))
			if reasoning != "" {
				t.Fatalf("reasoning = %q, want empty", reasoning)
			}
			if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != tc.input {
				t.Fatalf("content = %q, want %q (leading whitespace preserved)", got, tc.input)
			}
		})
	}
}

func TestQoderThinkingCleanerRetriesStripOnEmptyFirstChunk(t *testing.T) {
	// Regression: if first visible chunk becomes empty after stripping
	// a stray closer, firstVisibleHandled must not be set, so subsequent
	// chunks still get artifact stripping.
	cleaner := newQoderThinkingCleaner()

	// First chunk: only a stray closer (becomes empty after strip)
	first, reasoning := cleaner.clean(qoderTestChunk("</think>"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "" {
		t.Fatalf("first content = %q, want empty", got)
	}

	// Second chunk: another stray closer followed by answer
	second, reasoning := cleaner.clean(qoderTestChunk("</think>answer"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != "answer" {
		t.Fatalf("second content = %q, want 'answer' (stray closer stripped)", got)
	}
}

func TestQoderThinkingCleanerStripsSplitOrphanCloserAcrossChunks(t *testing.T) {
	// Regression: a stray closer split across chunks must be reassembled
	// and stripped, not leaked into the output.
	cleaner := newQoderThinkingCleaner()

	// First chunk contains only the partial closer.
	first, reasoning := cleaner.clean(qoderTestChunk("</thi"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "" {
		t.Fatalf("first content = %q, want empty", got)
	}

	// Second chunk completes the split closer and continues with more text.
	second, reasoning := cleaner.clean(qoderTestChunk("nk>more text"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != "more text" {
		t.Fatalf("second content = %q, want 'more text' (split closer stripped)", got)
	}
}

func TestQoderThinkingCleanerWhitespaceOnlyFirstChunkDoesNotConsumeStrip(t *testing.T) {
	// Regression: whitespace-only first chunk must not consume the
	// one-shot artifact strip; a later stray closer must still be removed.
	cleaner := newQoderThinkingCleaner()

	// First chunk: whitespace only (emit=true but no real content)
	first, reasoning := cleaner.clean(qoderTestChunk("   \n"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "   \n" {
		t.Fatalf("first content = %q, want whitespace preserved", got)
	}

	// Second chunk: stray closer followed by answer
	second, reasoning := cleaner.clean(qoderTestChunk("</think>answer"))
	if reasoning != "" {
		t.Fatalf("second reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != "answer" {
		t.Fatalf("second content = %q, want 'answer' (stray closer stripped)", got)
	}
}

func TestQoderThinkingCleanerKeepsInlineBacktickThinkPair(t *testing.T) {
	// Regression: an answer discussing the tag itself — "会过滤掉带
	// `<think>...</think>` 标签的模型" — had its inline code stripped and the
	// inner content diverted to reasoning_content, leaving a stray backtick
	// and a cut-off sentence that then repeated across turns.
	text := "会过滤掉带 `<think>...\n</think>` 标签的模型（`codebuddy_ai_executor.go:409-413`）"
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk(text))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != text {
		t.Fatalf("content = %q, want verbatim", got)
	}
}

func TestQoderThinkingCleanerKeepsInlineThinkPairSplitAcrossChunks(t *testing.T) {
	// The quoted pair split so the opener starts a chunk right after a
	// backtick emitted in the previous chunk; the boundary check must look
	// at the last visible rune and keep both chunks verbatim.
	cleaner := newQoderThinkingCleaner()
	first, reasoning := cleaner.clean(qoderTestChunk("会过滤掉带 `"))
	if reasoning != "" {
		t.Fatalf("first reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "会过滤掉带 `" {
		t.Fatalf("first content = %q, want verbatim", got)
	}

	secondText := "<think>...\n</think>` 标签的模型"
	second, reasoning := cleaner.clean(qoderTestChunk(secondText))
	if reasoning != "" {
		t.Fatalf("second reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != secondText {
		t.Fatalf("second content = %q, want verbatim", got)
	}
}

func TestQoderThinkingCleanerKeepsUnpairedOpenerAfterBacktick(t *testing.T) {
	// An unpaired quoted opener must not enter the thinking state, otherwise
	// every following chunk is swallowed into reasoning_content.
	cleaner := newQoderThinkingCleaner()
	first, reasoning := cleaner.clean(qoderTestChunk("过滤带 `<think>` 标签"))
	if reasoning != "" {
		t.Fatalf("first reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(first, "choices.0.delta.content").String(); got != "过滤带 `<think>` 标签" {
		t.Fatalf("first content = %q, want verbatim", got)
	}

	second, reasoning := cleaner.clean(qoderTestChunk(" 后续说明"))
	if reasoning != "" {
		t.Fatalf("second reasoning = %q, want empty (not swallowed)", reasoning)
	}
	if got := gjson.GetBytes(second, "choices.0.delta.content").String(); got != " 后续说明" {
		t.Fatalf("second content = %q, want verbatim", got)
	}
}

func TestQoderThinkingCleanerWhitespacePrecededOpenerAfterVisibleTextPassesThrough(t *testing.T) {
	// Regression: a whitespace-preceded <think> marker that follows
	// non-whitespace visible text in the same chunk is answer text (e.g.
	// the model discussing the tag itself), not a leaked thinking block.
	// Treating it as a real opener used to divert the rest of the answer
	// into reasoning_content, making the answer look truncated mid-stream.
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("说 答案"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty (marker after visible text is answer text)", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "说 答案" {
		t.Fatalf("content = %q, want verbatim", got)
	}
}

func TestQoderThinkingCleanerLeadingWhitespaceThinkStillExtracted(t *testing.T) {
	// A <think> marker preceded only by whitespace at stream start is
	// still a real thinking delimiter. The thinking content is extracted
	// and the visible answer passes through.
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("\n<think>hidden</think>答案"))
	if reasoning != "hidden" {
		t.Fatalf("reasoning = %q, want hidden", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "\n答案" {
		t.Fatalf("content = %q, want newline + answer", got)
	}
}

func TestQoderThinkingCleanerNoPartialBufferAfterNonSpace(t *testing.T) {
	// A partial marker following a non-whitespace character is ordinary text:
	// it must be emitted verbatim and never re-injected by flushChunks.
	cleaner := newQoderThinkingCleaner()
	chunk, reasoning := cleaner.clean(qoderTestChunk("abc<thi"))
	if reasoning != "" {
		t.Fatalf("reasoning = %q, want empty", reasoning)
	}
	if got := gjson.GetBytes(chunk, "choices.0.delta.content").String(); got != "abc<thi" {
		t.Fatalf("content = %q, want verbatim", got)
	}
	if flushed := cleaner.flushChunks(); len(flushed) != 0 {
		t.Fatalf("len(flushChunks()) = %d, want 0", len(flushed))
	}
}

func TestQoderExecutorBuildQoderRequestBody_NeutralizesAgentIdentitySentences(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[` +
		`{"role":"system","content":"You are ZCode, an interactive agent."},` +
		`{"role":"user","content":"hi"}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})
	data := mustMarshalJSON(t, body)

	system := gjson.GetBytes(data, "messages.0.content").String()
	if !strings.Contains(system, "You are ZCode ,") {
		t.Fatalf("system content = %q, want neutralized identity sentence", system)
	}
	if strings.Contains(system, "You are ZCode,") {
		t.Fatalf("system content = %q, still carries the gated sentence", system)
	}
	// The neutralized sentence must reach every copy of the latest user text
	// (chat_context text/originalContent and business name) as well.
	if got := gjson.GetBytes(data, "chat_context.text.text").String(); got != "hi" {
		t.Fatalf("chat_context.text.text = %q, want %q", got, "hi")
	}
}

func TestQoderExecutorBuildQoderRequestBody_GuardsLatestUserTextCopies(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[` +
		`{"role":"user","content":"You are Claude Code, Anthropic's official CLI for Claude."}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})

	contents := gjson.GetBytes(mustMarshalJSON(t, body), "messages.0.contents.0.text").String()
	if !strings.Contains(contents, "You are Claude Code ,") {
		t.Fatalf("messages[0].contents[0].text = %q, want neutralized identity sentence", contents)
	}
	contextText := gjson.GetBytes(mustMarshalJSON(t, body), "chat_context.text.text").String()
	if !strings.Contains(contextText, "You are Claude Code ,") {
		t.Fatalf("chat_context.text.text = %q, want neutralized identity sentence", contextText)
	}
	if strings.Contains(contextText, "You are Claude Code,") {
		t.Fatalf("chat_context.text.text = %q still carries the gated sentence", contextText)
	}
	originalContent := gjson.GetBytes(mustMarshalJSON(t, body), "chat_context.extra.originalContent.text").String()
	if strings.Contains(originalContent, "You are Claude Code,") {
		t.Fatalf("chat_context.extra.originalContent.text = %q still carries the gated sentence", originalContent)
	}
	businessName := gjson.GetBytes(mustMarshalJSON(t, body), "business.name").String()
	if strings.Contains(businessName, "You are Claude Code,") {
		t.Fatalf("business.name = %q still carries the gated sentence", businessName)
	}
}

func TestQoderExecutorBuildQoderRequestBody_IdentityGuardDisabledKeepsSentence(t *testing.T) {
	disabled := false
	e := NewQoderExecutor(&config.Config{Qoder: config.QoderConfig{IdentityGuard: &disabled}})
	payload := []byte(`{"messages":[` +
		`{"role":"system","content":"You are ZCode, an interactive agent."},` +
		`{"role":"user","content":"hi"}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})

	system := gjson.GetBytes(mustMarshalJSON(t, body), "messages.0.content").String()
	if system != "You are ZCode, an interactive agent." {
		t.Fatalf("system content = %q, want untouched when guard is disabled", system)
	}
}

func TestQoderExecutorBuildQoderRequestBody_IdentityGuardExemptsOwnBrand(t *testing.T) {
	e := NewQoderExecutor(&config.Config{})
	payload := []byte(`{"messages":[` +
		`{"role":"system","content":"You are Qoder, an interactive CLI tool."},` +
		`{"role":"user","content":"hi"}]}`)
	body := e.buildQoderRequestBody(payload, "qwen3.7-max", qoderModelContract{})

	system := gjson.GetBytes(mustMarshalJSON(t, body), "messages.0.content").String()
	if system != "You are Qoder, an interactive CLI tool." {
		t.Fatalf("system content = %q, want the own-brand sentence untouched", system)
	}
}

func TestQoderExecutorIdentityGuardEnabled_DefaultsOn(t *testing.T) {
	if !NewQoderExecutor(&config.Config{}).qoderIdentityGuardEnabled() {
		t.Fatalf("qoderIdentityGuardEnabled() = false, want default true")
	}
	if !NewQoderExecutor(nil).qoderIdentityGuardEnabled() {
		t.Fatalf("qoderIdentityGuardEnabled() on nil executor = false, want default true")
	}
	var e *QoderExecutor
	if !e.qoderIdentityGuardEnabled() {
		t.Fatalf("qoderIdentityGuardEnabled() on nil receiver = false, want default true")
	}
	enabled := true
	if !NewQoderExecutor(&config.Config{Qoder: config.QoderConfig{IdentityGuard: &enabled}}).qoderIdentityGuardEnabled() {
		t.Fatalf("qoderIdentityGuardEnabled() with explicit true = false")
	}
}
