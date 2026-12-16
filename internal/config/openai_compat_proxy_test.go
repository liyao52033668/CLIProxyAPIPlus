package config

import (
	"encoding/json"
	"gopkg.in/yaml.v3"
	"os"
	"path/filepath"
	"testing"
)

func TestCompatProxyConfigRoundTrip(t *testing.T) {
	const source = `# retained
openai-compatibility:
  - name: relay
    base-url: https://relay.test
    proxy-url: http://provider.test
    api-key-entries:
      - api-key: first
        proxy-url: direct
      - api-key: second
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(source), &cfg); err != nil {
		t.Fatal(err)
	}
	check := func(c *Config, proxy string) {
		t.Helper()
		if len(c.OpenAICompatibility) != 1 {
			t.Fatal("missing provider")
		}
		p := c.OpenAICompatibility[0]
		if p.ProxyURL != proxy || len(p.APIKeyEntries) != 2 || p.APIKeyEntries[0].EffectiveProxyURL(proxy) != "direct" || p.APIKeyEntries[1].EffectiveProxyURL(proxy) != proxy || p.APIKeyEntries[1].ProxyURL != "" {
			t.Fatal("incorrect provider or per-key proxy after round trip")
		}
	}
	check(&cfg, "http://provider.test")
	data, err := json.Marshal(cfg.OpenAICompatibility)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Config
	if err = json.Unmarshal(data, &decoded.OpenAICompatibility); err != nil {
		t.Fatal(err)
	}
	check(&decoded, "http://provider.test")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err = os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	for _, proxy := range []string{"http://new.test", ""} {
		cfg.OpenAICompatibility[0].ProxyURL = proxy
		if err = SaveConfigPreserveComments(path, &cfg); err != nil {
			t.Fatal(err)
		}
		data, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var saved Config
		if err = yaml.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		check(&saved, proxy)
	}
}
