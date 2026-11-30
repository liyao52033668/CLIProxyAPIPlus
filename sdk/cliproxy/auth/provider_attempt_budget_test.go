package auth

import "testing"

func apiKeyAuth(id, provider, baseURL string) *Auth {
	return &Auth{
		ID:         id,
		Provider:   provider,
		Status:     StatusActive,
		Attributes: map[string]string{"api_key": "key-" + id, "base_url": baseURL},
	}
}

func TestProviderAttemptCounterCapsOneGroup(t *testing.T) {
	counter := newProviderAttemptCounter(2)
	first := apiKeyAuth("a1", "gemini", "https://one.example.com")
	second := apiKeyAuth("a2", "gemini", "https://one.example.com")
	third := apiKeyAuth("a3", "gemini", "https://one.example.com")

	if !counter.allows(first) || !counter.allows(second) || !counter.allows(third) {
		t.Fatal("every credential must be eligible before any attempt")
	}
	if exhausted := counter.record(first); exhausted {
		t.Fatal("one attempt must not exhaust a limit of two")
	}
	if counter.excluded(third) {
		t.Fatal("the group must stay selectable below the cap")
	}
	if exhausted := counter.record(second); !exhausted {
		t.Fatal("the second attempt must exhaust the cap")
	}
	if !counter.excluded(third) {
		t.Fatal("remaining credentials of an exhausted group must be excluded")
	}
}

func TestProviderAttemptCounterSeparatesEndpoints(t *testing.T) {
	counter := newProviderAttemptCounter(1)
	first := apiKeyAuth("a1", "openai-compatibility", "https://one.example.com")
	other := apiKeyAuth("b1", "openai-compatibility", "https://two.example.com")

	counter.record(first)
	if counter.excluded(first) != true {
		t.Fatal("the attempted group must be exhausted")
	}
	if counter.excluded(other) {
		t.Fatal("a different base URL must be a different group")
	}
}

func TestProviderAttemptCounterNeverCapsOAuth(t *testing.T) {
	counter := newProviderAttemptCounter(1)
	oauth := &Auth{
		ID:         "oauth-1",
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
	}
	for i := 0; i < 5; i++ {
		if exhausted := counter.record(oauth); exhausted {
			t.Fatal("OAuth credentials are never capped")
		}
		if !counter.allows(oauth) {
			t.Fatal("OAuth credentials must stay eligible")
		}
	}
}

func TestNewProviderAttemptCounterDisabledByDefault(t *testing.T) {
	if counter := newProviderAttemptCounter(0); counter != nil {
		t.Fatal("a zero limit must disable the counter")
	}
	var disabled *providerAttemptCounter
	if !disabled.allows(apiKeyAuth("a1", "gemini", "")) {
		t.Fatal("a disabled counter allows everything")
	}
	if disabled.record(apiKeyAuth("a1", "gemini", "")) {
		t.Fatal("a disabled counter never exhausts a group")
	}
	if disabled.excluded(apiKeyAuth("a1", "gemini", "")) {
		t.Fatal("a disabled counter excludes nothing")
	}
}
