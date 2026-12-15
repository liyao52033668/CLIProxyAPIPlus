package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"testing"

	kiroauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/kiro"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

func TestBuildKiroEndpointConfigs(t *testing.T) {
	tests := []struct {
		name           string
		region         string
		expectedURL    string
		expectedOrigin string
		expectedName   string
	}{
		{
			name:           "Empty region - defaults to us-east-1",
			region:         "",
			expectedURL:    "https://q.us-east-1.amazonaws.com/generateAssistantResponse",
			expectedOrigin: "AI_EDITOR",
			expectedName:   "AmazonQ",
		},
		{
			name:           "us-east-1",
			region:         "us-east-1",
			expectedURL:    "https://q.us-east-1.amazonaws.com/generateAssistantResponse",
			expectedOrigin: "AI_EDITOR",
			expectedName:   "AmazonQ",
		},
		{
			name:           "ap-southeast-1",
			region:         "ap-southeast-1",
			expectedURL:    "https://q.ap-southeast-1.amazonaws.com/generateAssistantResponse",
			expectedOrigin: "AI_EDITOR",
			expectedName:   "AmazonQ",
		},
		{
			name:           "eu-west-1",
			region:         "eu-west-1",
			expectedURL:    "https://q.eu-west-1.amazonaws.com/generateAssistantResponse",
			expectedOrigin: "AI_EDITOR",
			expectedName:   "AmazonQ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configs := buildKiroEndpointConfigs(tt.region)

			if len(configs) != 2 {
				t.Fatalf("expected 2 endpoint configs, got %d", len(configs))
			}

			// Check primary endpoint (AmazonQ)
			primary := configs[0]
			if primary.URL != tt.expectedURL {
				t.Errorf("primary URL = %q, want %q", primary.URL, tt.expectedURL)
			}
			if primary.Origin != tt.expectedOrigin {
				t.Errorf("primary Origin = %q, want %q", primary.Origin, tt.expectedOrigin)
			}
			if primary.Name != tt.expectedName {
				t.Errorf("primary Name = %q, want %q", primary.Name, tt.expectedName)
			}
			if primary.AmzTarget != "" {
				t.Errorf("primary AmzTarget should be empty, got %q", primary.AmzTarget)
			}

			// Check fallback endpoint (CodeWhisperer)
			fallback := configs[1]
			if fallback.Name != "CodeWhisperer" {
				t.Errorf("fallback Name = %q, want %q", fallback.Name, "CodeWhisperer")
			}
			// CodeWhisperer fallback uses the same region as Q endpoint
			expectedRegion := tt.region
			if expectedRegion == "" {
				expectedRegion = kiroDefaultRegion
			}
			expectedFallbackURL := fmt.Sprintf("https://codewhisperer.%s.amazonaws.com/generateAssistantResponse", expectedRegion)
			if fallback.URL != expectedFallbackURL {
				t.Errorf("fallback URL = %q, want %q", fallback.URL, expectedFallbackURL)
			}
			if fallback.AmzTarget == "" {
				t.Error("fallback AmzTarget should NOT be empty")
			}
		})
	}
}

func TestGetKiroEndpointConfigs_NilAuth(t *testing.T) {
	configs := getKiroEndpointConfigs(nil)

	if len(configs) != 2 {
		t.Fatalf("expected 2 endpoint configs, got %d", len(configs))
	}

	// Should return default us-east-1 configs
	if configs[0].Name != "AmazonQ" {
		t.Errorf("first config Name = %q, want %q", configs[0].Name, "AmazonQ")
	}
	expectedURL := "https://q.us-east-1.amazonaws.com/generateAssistantResponse"
	if configs[0].URL != expectedURL {
		t.Errorf("first config URL = %q, want %q", configs[0].URL, expectedURL)
	}
}

func TestGetKiroEndpointConfigs_WithRegionFromProfileArn(t *testing.T) {
	auth := &cliproxyauth.Auth{
		Metadata: map[string]any{
			"profile_arn": "arn:aws:codewhisperer:ap-southeast-1:123456789012:profile/ABC",
		},
	}

	configs := getKiroEndpointConfigs(auth)

	if len(configs) != 2 {
		t.Fatalf("expected 2 endpoint configs, got %d", len(configs))
	}

	expectedURL := "https://q.ap-southeast-1.amazonaws.com/generateAssistantResponse"
	if configs[0].URL != expectedURL {
		t.Errorf("primary URL = %q, want %q", configs[0].URL, expectedURL)
	}
}

func TestGetKiroEndpointConfigs_WithApiRegionOverride(t *testing.T) {
	auth := &cliproxyauth.Auth{
		Metadata: map[string]any{
			"api_region":  "eu-central-1",
			"profile_arn": "arn:aws:codewhisperer:us-east-1:123456789012:profile/ABC",
		},
	}

	configs := getKiroEndpointConfigs(auth)

	// api_region should take precedence over profile_arn
	expectedURL := "https://q.eu-central-1.amazonaws.com/generateAssistantResponse"
	if configs[0].URL != expectedURL {
		t.Errorf("primary URL = %q, want %q", configs[0].URL, expectedURL)
	}
}

func TestGetKiroEndpointConfigs_PreferredEndpoint(t *testing.T) {
	tests := []struct {
		name              string
		preference        string
		expectedFirstName string
	}{
		{
			name:              "Prefer codewhisperer",
			preference:        "codewhisperer",
			expectedFirstName: "CodeWhisperer",
		},
		{
			name:              "Prefer ide (alias for codewhisperer)",
			preference:        "ide",
			expectedFirstName: "CodeWhisperer",
		},
		{
			name:              "Prefer amazonq",
			preference:        "amazonq",
			expectedFirstName: "AmazonQ",
		},
		{
			name:              "Prefer q (alias for amazonq)",
			preference:        "q",
			expectedFirstName: "AmazonQ",
		},
		{
			name:              "Prefer cli (alias for amazonq)",
			preference:        "cli",
			expectedFirstName: "AmazonQ",
		},
		{
			name:              "Unknown preference - no reordering",
			preference:        "unknown",
			expectedFirstName: "AmazonQ",
		},
		{
			name:              "Empty preference - no reordering",
			preference:        "",
			expectedFirstName: "AmazonQ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{
				Metadata: map[string]any{
					"preferred_endpoint": tt.preference,
				},
			}

			configs := getKiroEndpointConfigs(auth)

			if configs[0].Name != tt.expectedFirstName {
				t.Errorf("first endpoint Name = %q, want %q", configs[0].Name, tt.expectedFirstName)
			}
		})
	}
}

func TestGetKiroEndpointConfigs_PreferredEndpointFromAttributes(t *testing.T) {
	// Test that preferred_endpoint can also come from Attributes
	auth := &cliproxyauth.Auth{
		Metadata:   map[string]any{},
		Attributes: map[string]string{"preferred_endpoint": "codewhisperer"},
	}

	configs := getKiroEndpointConfigs(auth)

	if configs[0].Name != "CodeWhisperer" {
		t.Errorf("first endpoint Name = %q, want %q", configs[0].Name, "CodeWhisperer")
	}
}

func TestGetKiroEndpointConfigs_MetadataTakesPrecedenceOverAttributes(t *testing.T) {
	auth := &cliproxyauth.Auth{
		Metadata:   map[string]any{"preferred_endpoint": "amazonq"},
		Attributes: map[string]string{"preferred_endpoint": "codewhisperer"},
	}

	configs := getKiroEndpointConfigs(auth)

	// Metadata should take precedence
	if configs[0].Name != "AmazonQ" {
		t.Errorf("first endpoint Name = %q, want %q", configs[0].Name, "AmazonQ")
	}
}

func TestGetAuthValue(t *testing.T) {
	tests := []struct {
		name     string
		auth     *cliproxyauth.Auth
		key      string
		expected string
	}{
		{
			name: "From metadata",
			auth: &cliproxyauth.Auth{
				Metadata: map[string]any{"test_key": "metadata_value"},
			},
			key:      "test_key",
			expected: "metadata_value",
		},
		{
			name: "From attributes (fallback)",
			auth: &cliproxyauth.Auth{
				Attributes: map[string]string{"test_key": "attribute_value"},
			},
			key:      "test_key",
			expected: "attribute_value",
		},
		{
			name: "Metadata takes precedence",
			auth: &cliproxyauth.Auth{
				Metadata:   map[string]any{"test_key": "metadata_value"},
				Attributes: map[string]string{"test_key": "attribute_value"},
			},
			key:      "test_key",
			expected: "metadata_value",
		},
		{
			name: "Key not found",
			auth: &cliproxyauth.Auth{
				Metadata:   map[string]any{"other_key": "value"},
				Attributes: map[string]string{"another_key": "value"},
			},
			key:      "test_key",
			expected: "",
		},
		{
			name: "Nil metadata",
			auth: &cliproxyauth.Auth{
				Attributes: map[string]string{"test_key": "attribute_value"},
			},
			key:      "test_key",
			expected: "attribute_value",
		},
		{
			name:     "Both nil",
			auth:     &cliproxyauth.Auth{},
			key:      "test_key",
			expected: "",
		},
		{
			name: "Value is trimmed and lowercased",
			auth: &cliproxyauth.Auth{
				Metadata: map[string]any{"test_key": "  UPPER_VALUE  "},
			},
			key:      "test_key",
			expected: "upper_value",
		},
		{
			name: "Empty string value in metadata - falls back to attributes",
			auth: &cliproxyauth.Auth{
				Metadata:   map[string]any{"test_key": ""},
				Attributes: map[string]string{"test_key": "attribute_value"},
			},
			key:      "test_key",
			expected: "attribute_value",
		},
		{
			name: "Non-string value in metadata - falls back to attributes",
			auth: &cliproxyauth.Auth{
				Metadata:   map[string]any{"test_key": 123},
				Attributes: map[string]string{"test_key": "attribute_value"},
			},
			key:      "test_key",
			expected: "attribute_value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getAuthValue(tt.auth, tt.key)
			if result != tt.expected {
				t.Errorf("getAuthValue() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestGetAccountKey(t *testing.T) {
	tests := []struct {
		name    string
		auth    *cliproxyauth.Auth
		checkFn func(t *testing.T, result string)
	}{
		{
			name: "From client_id",
			auth: &cliproxyauth.Auth{
				Metadata: map[string]any{
					"client_id":     "test-client-id-123",
					"refresh_token": "test-refresh-token-456",
				},
			},
			checkFn: func(t *testing.T, result string) {
				expected := kiroauth.GetAccountKey("test-client-id-123", "test-refresh-token-456")
				if result != expected {
					t.Errorf("expected %s, got %s", expected, result)
				}
			},
		},
		{
			name: "From refresh_token only",
			auth: &cliproxyauth.Auth{
				Metadata: map[string]any{
					"refresh_token": "test-refresh-token-789",
				},
			},
			checkFn: func(t *testing.T, result string) {
				expected := kiroauth.GetAccountKey("", "test-refresh-token-789")
				if result != expected {
					t.Errorf("expected %s, got %s", expected, result)
				}
			},
		},
		{
			name: "Nil auth",
			auth: nil,
			checkFn: func(t *testing.T, result string) {
				if len(result) != 16 {
					t.Errorf("expected 16 char key, got %d chars", len(result))
				}
			},
		},
		{
			name: "Nil metadata",
			auth: &cliproxyauth.Auth{},
			checkFn: func(t *testing.T, result string) {
				if len(result) != 16 {
					t.Errorf("expected 16 char key, got %d chars", len(result))
				}
			},
		},
		{
			name: "Empty metadata",
			auth: &cliproxyauth.Auth{
				Metadata: map[string]any{},
			},
			checkFn: func(t *testing.T, result string) {
				if len(result) != 16 {
					t.Errorf("expected 16 char key, got %d chars", len(result))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getAccountKey(tt.auth)
			tt.checkFn(t, result)
		})
	}
}

func TestEndpointAliases(t *testing.T) {
	// Verify all expected aliases are defined
	expectedAliases := map[string]string{
		"codewhisperer": "codewhisperer",
		"ide":           "codewhisperer",
		"amazonq":       "amazonq",
		"q":             "amazonq",
		"cli":           "amazonq",
	}

	for alias, target := range expectedAliases {
		if actual, ok := endpointAliases[alias]; !ok {
			t.Errorf("missing alias %q", alias)
		} else if actual != target {
			t.Errorf("alias %q = %q, want %q", alias, actual, target)
		}
	}

	// Verify no unexpected aliases
	if len(endpointAliases) != len(expectedAliases) {
		t.Errorf("unexpected number of aliases: got %d, want %d", len(endpointAliases), len(expectedAliases))
	}
}

func TestMapModelToKiro_MapsClaudeOpus47Variants(t *testing.T) {
	executor := &KiroExecutor{}
	tests := []struct {
		name     string
		model    string
		expected string
	}{
		{
			name:     "kiro alias",
			model:    "kiro-claude-opus-4-7",
			expected: "claude-opus-4.7",
		},
		{
			name:     "kiro agentic alias",
			model:    "kiro-claude-opus-4-7-agentic",
			expected: "claude-opus-4.7",
		},
		{
			name:     "native hyphen alias",
			model:    "claude-opus-4-7",
			expected: "claude-opus-4.7",
		},
		{
			name:     "native dotted alias",
			model:    "claude-opus-4.7",
			expected: "claude-opus-4.7",
		},
		{
			name:     "native agentic alias",
			model:    "claude-opus-4.7-agentic",
			expected: "claude-opus-4.7",
		},
		{
			name:     "dated alias collapses to canonical version",
			model:    "claude-sonnet-4-5-20250929",
			expected: "claude-sonnet-4.5",
		},
		{
			name:     "amazonq prefix",
			model:    "amazonq-claude-sonnet-4-5",
			expected: "claude-sonnet-4.5",
		},
		{
			name:     "claude opus 4.5 hyphenated alias",
			model:    "kiro-claude-opus-4-5",
			expected: "claude-opus-4.5",
		},
		{
			name:     "claude opus 4.8 hyphenated alias",
			model:    "kiro-claude-opus-4-8",
			expected: "claude-opus-4.8",
		},
		{
			name:     "claude haiku 4.5 hyphenated alias",
			model:    "kiro-claude-haiku-4-5",
			expected: "claude-haiku-4.5",
		},
		{
			name:     "claude sonnet 4.6 hyphenated alias",
			model:    "kiro-claude-sonnet-4-6",
			expected: "claude-sonnet-4.6",
		},
		{
			name:     "minimax m2.1 hyphenated alias",
			model:    "kiro-minimax-m2-1",
			expected: "minimax-m2.1",
		},
		{
			name:     "claude opus 5.5 hyphenated alias",
			model:    "kiro-claude-opus-5-5",
			expected: "claude-opus-5.5",
		},
		{
			name:     "claude sonnet 5.5 hyphenated alias",
			model:    "kiro-claude-sonnet-5-5",
			expected: "claude-sonnet-5.5",
		},
		{
			name:     "claude opus 5.5 canonical ID",
			model:    "claude-opus-5.5",
			expected: "claude-opus-5.5",
		},
		{
			name:     "claude sonnet 5.5 canonical ID",
			model:    "claude-sonnet-5.5",
			expected: "claude-sonnet-5.5",
		},
		{
			name:     "non-Claude model passes through",
			model:    "kiro-glm-5",
			expected: "glm-5",
		},
		{
			name:     "non-Claude minimax versioned",
			model:    "kiro-minimax-m2-5",
			expected: "minimax-m2.5",
		},
		{
			name:     "gpt version with trailing codename (terra)",
			model:    "kiro-gpt-5-6-terra",
			expected: "gpt-5.6-terra",
		},
		{
			name:     "canonical gpt version remains unchanged",
			model:    "gpt-5.6-terra",
			expected: "gpt-5.6-terra",
		},
		{
			name:     "gpt version with trailing codename (sol)",
			model:    "kiro-gpt-5-6-sol",
			expected: "gpt-5.6-sol",
		},
		{
			name:     "gpt version with trailing codename (luna)",
			model:    "kiro-gpt-5-6-luna",
			expected: "gpt-5.6-luna",
		},
		{
			name:     "kimi version with trailing codename",
			model:    "kiro-kimi-k2-7-code",
			expected: "kimi-k2.7-code",
		},
		{
			name:     "canonical kimi version remains unchanged",
			model:    "kimi-k2.7-code",
			expected: "kimi-k2.7-code",
		},
		{
			name:     "deepseek versioned",
			model:    "kiro-deepseek-3-2",
			expected: "deepseek-3.2",
		},
		{
			name:     "canonical deepseek version remains unchanged",
			model:    "deepseek-3.2",
			expected: "deepseek-3.2",
		},
		{
			name:     "grok version keeps trailing build segment",
			model:    "kiro-grok-4-20-0309-reasoning",
			expected: "grok-4.20-0309-reasoning",
		},
		{
			name:     "canonical grok version remains unchanged",
			model:    "grok-4.20-0309-reasoning",
			expected: "grok-4.20-0309-reasoning",
		},
		{
			name:     "single digit segment left alone",
			model:    "kiro-claude-sonnet-5",
			expected: "claude-sonnet-5",
		},
		{
			name:     "identifier without trailing version unchanged",
			model:    "kiro-qwen3-coder-next",
			expected: "qwen3-coder-next",
		},
		{
			name:     "unknown model passes through unchanged",
			model:    "kiro-future-model-9",
			expected: "future-model-9",
		},
		{
			name:     "unknown date-like numeric ID passes through unchanged",
			model:    "kiro-model-2024-05-preview",
			expected: "model-2024-05-preview",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := executor.mapModelToKiro(tt.model)
			if got != tt.expected {
				t.Fatalf("mapModelToKiro(%q) = %q, want %q", tt.model, got, tt.expected)
			}
		})
	}
}

func TestIsKiroUnsupportedClientVersionError(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "matches upstream Kiro version rejection",
			body: `{"message":"This version of Kiro is no longer supported. Please update to the latest version of Kiro to continue.","reason":"FEATURE_NOT_SUPPORTED"}`,
			want: true,
		},
		{
			name: "ignores unrelated FEATURE_NOT_SUPPORTED",
			body: `{"message":"Requested capability is disabled for this tier.","reason":"FEATURE_NOT_SUPPORTED"}`,
			want: false,
		},
		{
			name: "ignores suspended account error",
			body: `{"message":"Account SUSPENDED","reason":"ACCESS_DENIED"}`,
			want: false,
		},
		{
			name: "ignores token expired error",
			body: `{"message":"The bearer token has expired","reason":"UNAUTHORIZED"}`,
			want: false,
		},
		{
			name: "ignores empty body",
			body: "",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isKiroUnsupportedClientVersionError(tt.body); got != tt.want {
				t.Fatalf("isKiroUnsupportedClientVersionError(%q) = %v, want %v", tt.body, got, tt.want)
			}
		})
	}
}

func TestApplyKiroTokenUsagePreservesCacheFields(t *testing.T) {
	detail := usage.Detail{}
	updated, hasPreciseInput := helps.ApplyKiroTokenUsage(&detail, map[string]interface{}{
		"outputTokens":          float64(12),
		"totalTokens":           float64(5000),
		"uncachedInputTokens":   float64(290),
		"cacheReadInputTokens":  float64(3822),
		"cacheWriteInputTokens": float64(17),
	})
	if !updated || !hasPreciseInput {
		t.Fatalf("applyKiroTokenUsage = (%v, %v), want (true, true)", updated, hasPreciseInput)
	}
	if detail.InputTokens != 290 || detail.OutputTokens != 12 {
		t.Fatalf("input/output = %d/%d, want 290/12", detail.InputTokens, detail.OutputTokens)
	}
	if detail.CacheReadTokens != 3822 || detail.CacheCreationTokens != 17 {
		t.Fatalf("cache read/creation = %d/%d, want 3822/17", detail.CacheReadTokens, detail.CacheCreationTokens)
	}
	if detail.CachedTokens != 3822 {
		t.Fatalf("CachedTokens = %d, want 3822", detail.CachedTokens)
	}
	if detail.TotalTokens != 5000 {
		t.Fatalf("TotalTokens = %d, want upstream total 5000", detail.TotalTokens)
	}
}

func TestApplyKiroTokenUsageOutputOnlyDoesNotMarkPreciseInput(t *testing.T) {
	detail := usage.Detail{}
	updated, hasPreciseInput := helps.ApplyKiroTokenUsage(&detail, map[string]interface{}{
		"outputTokens": float64(42),
	})
	if !updated || hasPreciseInput {
		t.Fatalf("applyKiroTokenUsage(outputOnly) = (%v, %v), want (true, false)", updated, hasPreciseInput)
	}
	if detail.OutputTokens != 42 {
		t.Fatalf("OutputTokens = %d, want 42", detail.OutputTokens)
	}
	// Context usage percentage fallback must still run when only outputTokens was reported.
	if got, ok := applyKiroContextUsageFallback(&detail, 10, hasPreciseInput); !ok || got != 20000 {
		t.Fatalf("applyKiroContextUsageFallback() = (%d, %v), want (20000, true)", got, ok)
	}
	if detail.TotalTokens != 0 {
		t.Fatalf("TotalTokens = %d, want 0 before finalizeKiroUsageTotal", detail.TotalTokens)
	}
	finalizeKiroUsageTotal(&detail)
	if detail.TotalTokens != 20042 {
		t.Fatalf("TotalTokens = %d, want 20042", detail.TotalTokens)
	}
}

func TestFinalizeKiroUsageTotalIncludesCacheBreakdown(t *testing.T) {
	detail := usage.Detail{
		InputTokens:         290,
		OutputTokens:        12,
		CacheReadTokens:     3822,
		CacheCreationTokens: 17,
	}
	finalizeKiroUsageTotal(&detail)
	if detail.TotalTokens != 4141 {
		t.Fatalf("TotalTokens = %d, want 4141", detail.TotalTokens)
	}
	// An explicit upstream total must be preserved.
	explicit := usage.Detail{InputTokens: 1, OutputTokens: 1, TotalTokens: 99}
	finalizeKiroUsageTotal(&explicit)
	if explicit.TotalTokens != 99 {
		t.Fatalf("explicit TotalTokens overwritten to %d", explicit.TotalTokens)
	}
}

func TestApplyKiroContextUsageFallbackSkippedWithPreciseUsage(t *testing.T) {
	detail := usage.Detail{InputTokens: 100}
	if got, ok := applyKiroContextUsageFallback(&detail, 50, true); ok || got != 0 {
		t.Fatalf("precise usage should skip fallback: got=%d ok=%v", got, ok)
	}
	if detail.InputTokens != 100 {
		t.Fatalf("precise input changed to %d", detail.InputTokens)
	}

	approx := usage.Detail{InputTokens: 1}
	if got, ok := applyKiroContextUsageFallback(&approx, 10, false); !ok || got != 20000 {
		t.Fatalf("fallback = %d/%v, want 20000/true", got, ok)
	}
	// Must not freeze TotalTokens before caller estimates OutputTokens.
	if approx.TotalTokens != 0 {
		t.Fatalf("approx.TotalTokens = %d, want 0 before caller finalizes total", approx.TotalTokens)
	}
	approx.OutputTokens = 55
	finalizeKiroUsageTotal(&approx)
	if approx.TotalTokens != 20055 {
		t.Fatalf("approx.TotalTokens = %d, want 20055", approx.TotalTokens)
	}
}

func buildTestKiroEventFrame(eventType string, payload []byte) []byte {
	var headers bytes.Buffer
	name := ":event-type"
	headers.WriteByte(byte(len(name)))
	headers.WriteString(name)
	headers.WriteByte(7) // string header type
	_ = binary.Write(&headers, binary.BigEndian, uint16(len(eventType)))
	headers.WriteString(eventType)

	totalLen := uint32(12 + headers.Len() + len(payload) + 4)
	var frame bytes.Buffer
	_ = binary.Write(&frame, binary.BigEndian, totalLen)
	_ = binary.Write(&frame, binary.BigEndian, uint32(headers.Len()))
	_ = binary.Write(&frame, binary.BigEndian, uint32(0)) // prelude CRC (unused)
	frame.Write(headers.Bytes())
	frame.Write(payload)
	_ = binary.Write(&frame, binary.BigEndian, uint32(0)) // message CRC (unused)
	return frame.Bytes()
}

func TestKiroParseEventStreamFullCacheHitAndContextFallback(t *testing.T) {
	exec := &KiroExecutor{}

	// Case 1: 100% cache hit (uncachedInputTokens=0, cacheReadInputTokens=4000)
	// followed by a legacy inputTokens field must NOT double-count cached tokens.
	var stream1 bytes.Buffer
	stream1.Write(buildTestKiroEventFrame("assistantResponseEvent", []byte(`{"content":"hello"}`)))
	stream1.Write(buildTestKiroEventFrame("messageMetadataEvent", []byte(`{
		"tokenUsage": {"uncachedInputTokens": 0, "cacheReadInputTokens": 4000, "outputTokens": 10},
		"inputTokens": 4000
	}`)))
	stream1.Write(buildTestKiroEventFrame("usageEvent", []byte(`{"inputTokens": 4000}`)))

	_, _, u1, _, err := exec.parseEventStream(&stream1)
	if err != nil {
		t.Fatalf("parseEventStream(cache hit) error = %v", err)
	}
	if u1.InputTokens != 0 || u1.CacheReadTokens != 4000 || u1.OutputTokens != 10 {
		t.Fatalf("cache-hit usage = %+v, want input=0 cacheRead=4000 output=10", u1)
	}
	if !kiroHasInputUsage(u1) {
		t.Fatal("kiroHasInputUsage() = false for 100% cache hit, want true")
	}

	// Case 2: Only outputTokens + contextUsagePercentage reported -> context fallback
	// populates InputTokens without prematurely freezing TotalTokens.
	var stream2 bytes.Buffer
	stream2.Write(buildTestKiroEventFrame("assistantResponseEvent", []byte(`{"content":"world"}`)))
	stream2.Write(buildTestKiroEventFrame("messageMetadataEvent", []byte(`{
		"tokenUsage": {"contextUsagePercentage": 5}
	}`)))

	_, _, u2, _, err := exec.parseEventStream(&stream2)
	if err != nil {
		t.Fatalf("parseEventStream(context fallback) error = %v", err)
	}
	if u2.InputTokens != 10000 {
		t.Fatalf("u2.InputTokens = %d, want 10000", u2.InputTokens)
	}
	if u2.TotalTokens != 0 {
		t.Fatalf("u2.TotalTokens = %d, want 0 so caller can estimate OutputTokens before finalizing", u2.TotalTokens)
	}
	u2.OutputTokens = 25
	finalizeKiroUsageTotal(&u2)
	if u2.TotalTokens != 10025 {
		t.Fatalf("u2.TotalTokens = %d, want 10025", u2.TotalTokens)
	}
}

func TestKiroUsagePreciseFieldsSurviveCompatibilityEvents(t *testing.T) {
	for _, eventType := range []string{"supplementaryWebLinksEvent", "usageEvent", "unrecognizedEvent"} {
		t.Run(eventType, func(t *testing.T) {
			var stream bytes.Buffer
			stream.Write(buildTestKiroEventFrame("assistantResponseEvent", []byte(`{"content":"hello"}`)))
			stream.Write(buildTestKiroEventFrame("metadataEvent", []byte(`{"tokenUsage":{"uncachedInputTokens":100,"cacheReadInputTokens":900,"outputTokens":0}}`)))
			stream.Write(buildTestKiroEventFrame(eventType, []byte(`{"inputTokens":1000,"outputTokens":42,"usage":{"prompt_tokens":1000}}`)))
			_, _, got, _, err := (&KiroExecutor{}).parseEventStream(&stream)
			if err != nil || got.InputTokens != 100 || got.CacheReadTokens != 900 || got.OutputTokens != 0 {
				t.Fatalf("got %+v, err=%v", got, err)
			}
		})
	}
}

func TestKiroUsageCacheOnlyAndExplicitZero(t *testing.T) {
	var stats helps.KiroUsageState
	got := usage.Detail{InputTokens: 10000}
	stats.Observe(&got, map[string]any{"tokenUsage": map[string]any{"cacheReadInputTokens": 10000, "outputTokens": 100}})
	stats.Observe(&got, map[string]any{"usage": map[string]any{"input_tokens": 10000}})
	finalizeKiroUsageTotal(&got)
	if got.InputTokens != 0 || got.TotalTokens != 10100 {
		t.Fatalf("estimated input double counted: %+v", got)
	}
	stats = helps.KiroUsageState{}
	got = usage.Detail{}
	stats.Observe(&got, map[string]any{"tokenUsage": map[string]any{"uncachedInputTokens": 0, "outputTokens": 0}})
	stats.Observe(&got, map[string]any{"tokenUsage": map[string]any{"cacheWriteInputTokens": 23}})
	if !stats.HasInput || !stats.HasOutput || got.CachedTokens != 0 || got.CacheCreationTokens != 23 {
		t.Fatalf("explicit zero or cache write lost: %+v, %+v", stats, got)
	}
}
