package auth

import (
	"net/url"
	"strings"
)

// providerAttemptCounter caps how many API-key credentials of one provider
// group a single request may attempt.
//
// Without it, a provider configured with many cheap keys and a high priority
// consumes the whole max-retry-credentials allowance before a different provider
// is ever tried: the request keeps burning keys inside one group while the
// fallback channel is never reached. OAuth credentials are never counted, since
// they are not interchangeable keys.
type providerAttemptCounter struct {
	limit  int
	counts map[string]int
	// blockedProviders remembers providers whose whole group is already at the
	// cap, so their credentials are excluded from further selection.
	blockedProviders map[string]struct{}
}

func newProviderAttemptCounter(limit int) *providerAttemptCounter {
	if limit <= 0 {
		return nil
	}
	return &providerAttemptCounter{
		limit:            limit,
		counts:           make(map[string]int),
		blockedProviders: make(map[string]struct{}),
	}
}

// providerAttemptGroupKey identifies the scheduling group a credential belongs
// to. Credentials that share a provider and upstream endpoint compete for the
// same capacity, so a per-group cap has to key on both: several
// OpenAI-compatible entries can share the "openai-compatibility" provider while
// pointing at entirely different services.
func providerAttemptGroupKey(auth *Auth) string {
	if auth == nil {
		return ""
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if provider == "" {
		return ""
	}
	baseURL := ""
	if auth.Attributes != nil {
		baseURL = strings.TrimSpace(auth.Attributes["base_url"])
	}
	if baseURL == "" && auth.Metadata != nil {
		if raw, ok := auth.Metadata["base_url"].(string); ok {
			baseURL = strings.TrimSpace(raw)
		}
	}
	if baseURL == "" {
		return provider
	}
	if parsed, errParse := url.Parse(baseURL); errParse == nil && parsed.Host != "" {
		return provider + "|" + strings.ToLower(parsed.Host+parsed.Path)
	}
	return provider + "|" + strings.ToLower(strings.TrimRight(baseURL, "/"))
}

// allows reports whether another credential from this group may be attempted.
func (c *providerAttemptCounter) allows(auth *Auth) bool {
	if c == nil || auth == nil {
		return true
	}
	if strings.EqualFold(auth.AuthKind(), AuthKindOAuth) {
		return true
	}
	key := providerAttemptGroupKey(auth)
	if key == "" {
		return true
	}
	if _, blocked := c.blockedProviders[key]; blocked {
		return false
	}
	return c.counts[key] < c.limit
}

// record charges one attempt against the credential's group and reports whether
// the group is now exhausted.
func (c *providerAttemptCounter) record(auth *Auth) bool {
	if c == nil || auth == nil {
		return false
	}
	if strings.EqualFold(auth.AuthKind(), AuthKindOAuth) {
		return false
	}
	key := providerAttemptGroupKey(auth)
	if key == "" {
		return false
	}
	c.counts[key]++
	if c.counts[key] >= c.limit {
		c.blockedProviders[key] = struct{}{}
		return true
	}
	return false
}

// excluded reports whether the credential belongs to an exhausted group.
func (c *providerAttemptCounter) excluded(auth *Auth) bool {
	if c == nil || auth == nil {
		return false
	}
	if strings.EqualFold(auth.AuthKind(), AuthKindOAuth) {
		return false
	}
	key := providerAttemptGroupKey(auth)
	if key == "" {
		return false
	}
	_, blocked := c.blockedProviders[key]
	return blocked
}

// excludeProviderGroupFromTried adds every still-eligible credential of the
// exhausted group to tried, so the next selection skips the group entirely.
func (m *Manager) excludeProviderGroupFromTried(counter *providerAttemptCounter, exhausted *Auth, tried map[string]struct{}) {
	if m == nil || counter == nil || exhausted == nil || tried == nil {
		return
	}
	key := providerAttemptGroupKey(exhausted)
	if key == "" {
		return
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id, candidate := range m.auths {
		if candidate == nil || providerAttemptGroupKey(candidate) != key {
			continue
		}
		tried[id] = struct{}{}
	}
}
