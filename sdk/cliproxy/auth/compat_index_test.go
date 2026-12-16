package auth

import "testing"

func TestCompatIndexWithEmptyID(t *testing.T) {
	a := &Auth{Provider: "openai-compatibility", Attributes: map[string]string{"api_key": "key", "base_url": "https://relay.test", "compat_index_by_id": "true"}}
	if got := a.indexSeed(); got != "openai-compatibility:https://relay.test+key" {
		t.Fatalf("unexpected index seed %q", got)
	}
}
