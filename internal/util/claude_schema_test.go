package util

import "testing"

func TestNormalizeClaudeToolInputSchema(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "mutually exclusive allOf properties forbid only the conflicting field",
			input:    `{"properties":{"mode":{"enum":["read"]}},"allOf":[{"properties":{"mode":{"const":"write"}}}]}`,
			expected: `{"type":"object","properties":{"mode":{"not":{}}}}`,
		}, {
			name:     "disjoint root and oneOf enums stay impossible when required",
			input:    `{"properties":{"mode":{"const":"read"}},"required":["mode"],"oneOf":[{"properties":{"mode":{"const":"write"}}},{"properties":{"mode":{"const":"delete"}}}]}`,
			expected: `{"type":"object","required":["mode"],"properties":{"mode":{"not":{}}}}`,
		}, {
			name: "root anyOf without type",
			input: `{
				"anyOf": [
					{"type":"object","properties":{"a":{"type":"string"}}},
					{"type":"object","properties":{"b":{"type":"integer"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"a":{"type":"string"},
					"b":{"type":"integer"}
				}
			}`,
		},
		{
			name: "root oneOf keeps nested union",
			input: `{
				"type":"object",
				"properties":{
					"nested":{"oneOf":[{"type":"string"},{"type":"number"}]}
				},
				"oneOf":[
					{"properties":{"a":{"type":"string"}},"required":["a"]},
					{"properties":{"b":{"type":"string"}},"required":["b"]}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"nested":{"oneOf":[{"type":"string"},{"type":"number"}]},
					"a":{"type":"string"},
					"b":{"type":"string"}
				}
			}`,
		},
		{
			name: "root anyOf drops alternative required fields",
			input: `{
				"type":"object",
				"properties":{"a":{"type":"string"},"b":{"type":"string"}},
				"anyOf":[{"required":["a"]},{"required":["b"]}]
			}`,
			expected: `{
				"type":"object",
				"properties":{"a":{"type":"string"},"b":{"type":"string"}}
			}`,
		},
		{
			name: "root allOf merges properties and required fields",
			input: `{
				"type":"object",
				"properties":{"base":{"type":"boolean"}},
				"required":["base"],
				"allOf":[
					{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]},
					{"properties":{"b":{"type":"integer"}},"required":["a","b"]}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"base":{"type":"boolean"},
					"a":{"type":"string"},
					"b":{"type":"integer"}
				},
				"required":["base","a","b"]
			}`,
		},
		{
			name: "ordinary object schema",
			input: `{
				"type":"object",
				"properties":{"query":{"type":"string"}},
				"required":["query"],
				"additionalProperties":false
			}`,
			expected: `{
				"type":"object",
				"properties":{"query":{"type":"string"}},
				"required":["query"],
				"additionalProperties":false
			}`,
		},
		{
			name:     "invalid schema",
			input:    `{"type":`,
			expected: `{"type":"object","properties":{}}`,
		},
		{
			name:     "boolean schema",
			input:    `true`,
			expected: `{"type":"object","properties":{}}`,
		},
		{
			name: "allOf processed before oneOf preserves base metadata and intersects union enum",
			input: `{
				"type": "object",
				"allOf": [
					{
						"type": "object",
						"properties": {
							"mode": {"type": "string", "description": "execution mode"},
							"shared": {"type": "string", "minLength": 1}
						},
						"required": ["mode"]
					},
					{
						"type": "object",
						"properties": {
							"shared": {"description": "shared field", "enum": ["x", "y"]}
						}
					}
				],
				"oneOf": [
					{"properties": {"mode": {"const": "fast"}, "fast_opt": {"type": "boolean"}}},
					{"properties": {"mode": {"const": "safe"}, "safe_opt": {"type": "integer"}}}
				]
			}`,
			expected: `{
				"type": "object",
				"properties": {
					"mode": {"type": "string", "description": "execution mode", "enum": ["fast", "safe"]},
					"shared": {"type": "string", "minLength": 1, "description": "shared field", "enum": ["x", "y"]},
					"fast_opt": {"type": "boolean"},
					"safe_opt": {"type": "integer"}
				},
				"required": ["mode"]
			}`,
		},
		{
			name: "nested allOf inside anyOf branch is flattened",
			input: `{
				"anyOf": [
					{
						"allOf": [
							{"properties": {"kind": {"type": "string", "const": "a"}}},
							{"properties": {"payload": {"type": "string"}}}
						]
					},
					{
						"properties": {"kind": {"type": "string", "const": "b"}, "count": {"type": "integer"}}
					}
				]
			}`,
			expected: `{
				"type": "object",
				"properties": {
					"kind": {"type": "string", "enum": ["a", "b"]},
					"payload": {"type": "string"},
					"count": {"type": "integer"}
				}
			}`,
		},
		{
			name: "union property with empty discrete sets never emits empty enum array",
			input: `{
				"anyOf": [
					{"properties": {"tag": {"type": "string", "enum": ["a"], "const": "b"}}},
					{"properties": {"tag": {"type": "string", "enum": []}}}
				]
			}`,
			expected: `{
				"type": "object",
				"properties": {
					"tag": {"type": "string", "not": {}}
				}
			}`,
		},
		{
			name: "union merges distinct types and deduplicates canonical JSON numbers and objects",
			input: `{
				"anyOf": [
					{"properties": {"val": {"type": "integer", "enum": [1, {"b": 2, "a": 1}]}}},
					{"properties": {"val": {"type": "string", "enum": [1.0, 1e0, {"a": 1, "b": 2}, "ok"]}}}
				]
			}`,
			expected: `{
				"type": "object",
				"properties": {
					"val": {"type": ["integer", "string"], "enum": [1, {"b": 2, "a": 1}, "ok"]}
				}
			}`,
		},
		{
			name: "root enum intersected with union enum covering all object branches",
			input: `{
				"type": "object",
				"properties": {
					"action": {"type": "string", "enum": ["read", "write", "delete"]}
				},
				"oneOf": [
					{"properties": {"action": {"const": "read"}}},
					{"properties": {"action": {"const": "write"}}}
				]
			}`,
			expected: `{
				"type": "object",
				"properties": {
					"action": {"type": "string", "enum": ["read", "write"]}
				}
			}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := NormalizeClaudeToolInputSchema([]byte(test.input))
			compareJSON(t, test.expected, string(actual))
		})
	}
}

func TestHasUnsupportedUnicodePropertyEscape(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		want    bool
	}{
		{
			name:    "Artifact regex with multiple \\p escapes",
			pattern: `^(?!__.*__$)[^\p{Cc}\p{Cf}\p{Zl}\p{Zp}"\./[\]]{1,200}$`,
			want:    true,
		},
		{
			name:    "Uppercase \\P property escape",
			pattern: `^\P{L}+$`,
			want:    true,
		},
		{
			name:    "Escaped backslash before p is literal and safe",
			pattern: `^\\p{Cc}$`,
			want:    false,
		},
		{
			name:    "Three backslashes means literal backslash plus real \\p escape",
			pattern: `^\\\p{Cc}$`,
			want:    true,
		},
		{
			name:    "Four backslashes means two literal backslashes",
			pattern: `^\\\\p{Cc}$`,
			want:    false,
		},
		{
			name:    "Standard hex character pattern",
			pattern: `^[0-9a-f]{32}$`,
			want:    false,
		},
		{
			name:    "Negative lookahead without unicode properties",
			pattern: `^(?!__.*__$).{1,200}$`,
			want:    false,
		},
		{
			name:    "Backreference safe in Python re",
			pattern: `^(a)\1$`,
			want:    false,
		},
		{
			name:    "Octal NUL escape rejected by strict validators",
			pattern: `^[^\0]*$`,
			want:    true,
		},
		{
			name:    "Hex NUL escape is the accepted spelling",
			pattern: `^[^\x00]*$`,
			want:    false,
		},
		{
			name:    "Escaped backslash before zero is literal and safe",
			pattern: `^\\0$`,
			want:    false,
		},
		{
			name:    "Trailing single backslash",
			pattern: `abc\`,
			want:    false,
		},
		{
			name:    "Backslash followed by p without brace",
			pattern: `\p`,
			want:    false,
		},
		{
			name:    "Backslash followed by p and brace without close",
			pattern: `\p{`,
			want:    true,
		},
		{
			name:    "Empty string",
			pattern: ``,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HasUnsupportedUnicodePropertyEscape(tt.pattern)
			if got != tt.want {
				t.Errorf("HasUnsupportedUnicodePropertyEscape(%q) = %v, want %v", tt.pattern, got, tt.want)
			}
		})
	}
}
