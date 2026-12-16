package management

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestCompatProxyCandidatesAndTransport(t *testing.T) {
	p := config.OpenAICompatibility{Name: "relay", BaseURL: "https://example.test/API", ProxyURL: "direct"}
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{p}}
	cfg.ProxyURL = "http://global.test:8080"
	h := &Handler{cfg: cfg}
	a := &coreauth.Auth{Provider: "relay", Attributes: map[string]string{"compat_name": "relay", "base_url": "HTTPS://EXAMPLE.TEST/API"}}
	check := func(want ...string) {
		t.Helper()
		if got := h.apiCallProxyCandidates(a); !slices.Equal(got, want) {
			t.Fatalf("candidates=%v, want %v", got, want)
		}
	}
	check("direct", cfg.ProxyURL)
	if _, proxied := h.apiCallTransportWithMode(a); proxied {
		t.Fatal("keyless direct setting did not override global proxy")
	}
	a.Attributes["base_url"] = "https://example.test/api"
	check(cfg.ProxyURL)
	a.Attributes["base_url"] = p.BaseURL
	other := p
	other.ProxyURL = "http://other.test:8080"
	cfg.OpenAICompatibility = append(cfg.OpenAICompatibility, other)
	check(cfg.ProxyURL)
	cfg.OpenAICompatibility[1].Disabled = true
	check("direct", cfg.ProxyURL)
	p.APIKeyEntries = []config.OpenAICompatibilityAPIKey{{APIKey: "key", ProxyURL: "://invalid"}}
	p.ProxyURL = "http://provider.test:8888"
	cfg.OpenAICompatibility = []config.OpenAICompatibility{p}
	check(cfg.ProxyURL)
	a.Attributes["api_key"] = "key"
	a.ProxyURL = " ://invalid "
	check("://invalid", p.ProxyURL, cfg.ProxyURL)
	transport, proxied := h.apiCallTransportWithMode(a)
	tr, ok := transport.(*http.Transport)
	if !proxied || !ok || tr.Proxy == nil {
		t.Fatal("expected provider proxy transport")
	}
	u, err := tr.Proxy(httptest.NewRequest(http.MethodGet, p.BaseURL, nil))
	if err != nil || u == nil || u.String() != p.ProxyURL {
		t.Fatalf("provider proxy = %v, err=%v", u, err)
	}
	a.ProxyURL = ""
	p.APIKeyEntries[0].ProxyURL = "direct"
	check("direct", p.ProxyURL, cfg.ProxyURL)
	if _, proxied = h.apiCallTransportWithMode(a); proxied {
		t.Fatal("explicit key direct setting must win")
	}
	other = p
	other.APIKeyEntries = []config.OpenAICompatibilityAPIKey{{APIKey: "key", ProxyURL: "http://other.test"}}
	cfg.OpenAICompatibility = append(cfg.OpenAICompatibility, other)
	check(cfg.ProxyURL)
	cfg.OpenAICompatibility[1].Disabled = true
	check("direct", p.ProxyURL, cfg.ProxyURL)
	cfg.OpenAICompatibility[0].Name = ""
	check(cfg.ProxyURL)
	a.Provider = "openai-compatibility"
	delete(a.Attributes, "compat_name")
	check("direct", p.ProxyURL, cfg.ProxyURL)
}

func TestCompatKeylessManagementIndex(t *testing.T) {
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{Name: "relay", BaseURL: "https://example.test", ProxyURL: "direct"}}}
	auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: cfg, IDGenerator: synthesizer.NewStableIDGenerator()})
	if err != nil || len(auths) != 1 {
		t.Fatalf("synthesis count=%d err=%v", len(auths), err)
	}
	m := coreauth.NewManager(nil, nil, nil)
	if _, err = m.Register(t.Context(), auths[0]); err != nil {
		t.Fatal(err)
	}
	view := (&Handler{cfg: cfg, authManager: m}).openAICompatibilityWithAuthIndex()
	if len(view) != 1 || view[0].AuthIndex == "" || view[0].AuthIndex != auths[0].EnsureIndex() {
		t.Fatal("keyless management index does not match live route")
	}
}

func TestCompatProxyHTTPWrite(t *testing.T) {
	cfg := &config.Config{}
	h := &Handler{cfg: cfg, configFilePath: writeTestConfigFile(t)}
	write := func(method, body, want string, cooling bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(method, "/v0/management/openai-compatibility", strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		if method == http.MethodPut {
			h.PutOpenAICompat(ctx)
		} else {
			h.PatchOpenAICompat(ctx)
		}
		if rec.Code != http.StatusOK || len(cfg.OpenAICompatibility) != 1 {
			t.Fatalf("status=%d, body=%s", rec.Code, rec.Body.String())
		}
		got := cfg.OpenAICompatibility[0]
		if got.ProxyURL != want || got.DisableCooling != cooling {
			t.Fatalf("proxy=%q disable-cooling=%t", got.ProxyURL, got.DisableCooling)
		}
	}
	write(http.MethodPut, `[{"name":"relay","prefix":"v1","base-url":"https://example.test","proxy-url":" direct ","disable-cooling":true}]`, "direct", true)
	before := time.Unix(1, 0).UTC()
	cfg.OpenAICompatibility[0].UpdatedAt = &before
	write(http.MethodPut, `[{"name":" relay ","prefix":"/v1/","base-url":" https://example.test ","proxy-url":"direct","disable-cooling":true}]`, "direct", true)
	if stamp := cfg.OpenAICompatibility[0].UpdatedAt; stamp == nil || !stamp.Equal(before) {
		t.Fatal("equivalent PUT refreshed timestamp")
	}
	write(http.MethodPatch, `{"index":0,"value":{"priority":2}}`, "direct", true)
	write(http.MethodPatch, `{"index":0,"value":{"proxy-url":" http://relay.test ","disable-cooling":false}}`, "http://relay.test", false)
	write(http.MethodPatch, `{"index":0,"value":{"proxy-url":""}}`, "", false)
	write(http.MethodPatch, `{"index":0,"value":{"proxy-url":"direct","disable-cooling":true}}`, "direct", true)
	write(http.MethodPut, `[{"name":"relay","base-url":"https://example.test"}]`, "", false)
}
