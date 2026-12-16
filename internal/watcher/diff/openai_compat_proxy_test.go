package diff

import (
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"strings"
	"testing"
)

func TestCompatProxyDiff(t *testing.T) {
	entry := func(proxy, key, override string) []config.OpenAICompatibility {
		return []config.OpenAICompatibility{{Name: "relay", BaseURL: "https://base.test", ProxyURL: proxy, APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: key, ProxyURL: override}}}}
	}
	for _, tc := range [][2]string{{"", "http://secret.test"}, {"http://secret.test", "direct"}, {"http://secret.test", ""}} {
		log := strings.Join(DiffOpenAICompatibility(entry(tc[0], "key", ""), entry(tc[1], "key", "")), " ")
		if !strings.Contains(log, "proxy-url updated") || strings.Contains(log, "secret.test") {
			t.Fatalf("unexpected diff: %q", log)
		}
	}
	if log := DiffOpenAICompatibility(entry(" direct ", " key ", " http://key.test "), entry("direct", "key", "http://key.test")); len(log) != 0 {
		t.Fatalf("whitespace-only diff: %v", log)
	}
}
