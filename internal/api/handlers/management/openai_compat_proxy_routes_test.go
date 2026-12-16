package management

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/diff"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestCompatProxyRouteIdentity(t *testing.T) {
	key := config.OpenAICompatibilityAPIKey{APIKey: "key"}
	p := config.OpenAICompatibility{Name: "relay", BaseURL: "https://example.test", APIKeyEntries: []config.OpenAICompatibilityAPIKey{key}, DisableCooling: true}
	synth := func(entries ...config.OpenAICompatibility) []*coreauth.Auth {
		t.Helper()
		auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: &config.Config{OpenAICompatibility: entries}, IDGenerator: synthesizer.NewStableIDGenerator()})
		if err != nil {
			t.Fatal(err)
		}
		return auths
	}
	original := synth(p)[0]
	legacy := (&coreauth.Auth{Provider: "relay", Attributes: map[string]string{"compat_name": "relay", "base_url": p.BaseURL, "api_key": "key"}}).EnsureIndex()
	p.ProxyURL = "http://proxy-a.test"
	updated := synth(p)[0]
	if updated.ID != original.ID || updated.EnsureIndex() != legacy || updated.ProxyURL != p.ProxyURL {
		t.Fatal("inherited proxy changed credential identity or was not applied")
	}
	other := p
	other.ProxyURL = "http://proxy-b.test"
	disabled := p
	disabled.Disabled = true
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{disabled, p, other}}
	routes := synth(cfg.OpenAICompatibility...)
	if len(routes) != 2 || routes[0].ID == routes[1].ID || routes[0].EnsureIndex() == routes[1].EnsureIndex() {
		t.Fatal("active routes must be distinguishable")
	}
	m := coreauth.NewManager(nil, nil, nil)
	for _, a := range routes {
		if _, err := m.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handler{cfg: cfg, authManager: m}
	view := h.openAICompatibilityWithAuthIndex()
	if view[0].APIKeyEntries[0].AuthIndex != "" {
		t.Fatal("disabled provider has a live index")
	}
	for i, a := range routes {
		if got := view[i+1].APIKeyEntries[0].AuthIndex; got != a.EnsureIndex() {
			t.Fatalf("wrong route index at %d", i)
		}
	}
	data, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var saved []config.OpenAICompatibility
	if err = json.Unmarshal(data, &saved); err != nil || !saved[1].DisableCooling || saved[1].APIKeyEntries[0].ProxyURL != "" {
		t.Fatal("management round-trip changed cooling or materialized inherited proxy")
	}
	p.APIKeyEntries = nil
	before := synth(p)[0]
	p.ProxyURL = "direct"
	after := synth(p)[0]
	if before.ID != after.ID || after.ProxyURL != "direct" {
		t.Fatal("keyless provider lost identity or proxy")
	}
}

func TestCompatProxyFallbackIsolation(t *testing.T) {
	keys := []config.OpenAICompatibilityAPIKey{{APIKey: " Key ", ProxyURL: " direct "}}
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{
		{Name: "relay", BaseURL: "https://a.test", ProxyURL: "http://wrong.test", APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "Key"}}},
		{Name: "relay", BaseURL: "https://b.test", ProxyURL: "http://b.test", APIKeyEntries: keys},
	}}
	cfg.SanitizeOpenAICompatibility()
	if keys[0].APIKey != " Key " || keys[0].ProxyURL != " direct " {
		t.Fatal("sanitization modified shared key entries")
	}
	a := &coreauth.Auth{Provider: "relay", Attributes: map[string]string{"base_url": "https://b.test"}}
	resolve := func(key string) string { return resolveOpenAICompatAPIKeyProxyURL(cfg, a, key, "relay", "relay") }
	if resolve("Key") != "direct" || resolve("key") != "" {
		t.Fatal("proxy lookup ignored endpoint, key case or explicit direct")
	}
	cfg.OpenAICompatibility[1].APIKeyEntries[0].ProxyURL = ""
	if resolve("Key") != "http://b.test" {
		t.Fatal("missing provider fallback")
	}
	cfg.OpenAICompatibility[1].ProxyURL = ""
	if resolve("Key") != "" {
		t.Fatal("unexpected fallback to another provider")
	}
	old := cfg.OpenAICompatibility[1]
	next := old
	next.APIKeyEntries = []config.OpenAICompatibilityAPIKey{{APIKey: "Key", ProxyURL: "http://secret.test"}}
	log := strings.Join(diff.DiffOpenAICompatibility([]config.OpenAICompatibility{old}, []config.OpenAICompatibility{next}), " ")
	if !strings.Contains(log, "proxy-url") || strings.Contains(log, "secret.test") || strings.Contains(log, "Key") {
		t.Fatal("missing or unredacted proxy change")
	}
}
