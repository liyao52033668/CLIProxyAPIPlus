package helps

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFreebuffNormalizeRequestPayloadClampsEffortAndSchemas(t *testing.T) {
	input := []byte(`{
		"model": "alias",
		"messages": [{"role":"user","content":"hi"}],
		"reasoning_effort": "xhigh",
		"tools": [{
			"type": "function",
			"function": {
				"name": "lookup",
				"parameters": {
					"type": "object",
					"definitions": {"Thing": {"type": "string"}},
					"properties": {
						"q": {"$ref": "#/definitions/Thing"},
						"n": {"anyOf": [{"type": "integer"}, {"type": "null"}]},
						"type": {"type": ["string", "null"]},
						"enum": {"enum": ["a", "a", null]}
					}
				}
			}
		}]
	}`)

	out, err := FreebuffNormalizeRequestPayload(input, "z-ai/glm-5.3-flash")
	if err != nil {
		t.Fatalf("FreebuffNormalizeRequestPayload() error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("unmarshal normalized payload: %v", err)
	}
	if decoded["model"] != "z-ai/glm-5.3-flash" {
		t.Fatalf("model = %v, want catalog model id", decoded["model"])
	}
	if decoded["reasoning_effort"] != "max" {
		t.Fatalf("reasoning_effort = %v, want max (xhigh clamped to glm ladder)", decoded["reasoning_effort"])
	}
	params := decoded["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	props := params["properties"].(map[string]any)
	if got := props["q"].(map[string]any)["type"]; got != "string" {
		t.Fatalf("q = %#v, want resolved $ref string", props["q"])
	}
	if _, exists := props["q"].(map[string]any)["$ref"]; exists {
		t.Fatalf("q still carries $ref: %#v", props["q"])
	}
	if got := props["n"].(map[string]any)["type"]; got != "integer" {
		t.Fatalf("n = %#v, want nullable anyOf simplified to integer", props["n"])
	}
	if got := props["type"].(map[string]any)["type"]; got != "string" {
		t.Fatalf("type = %#v, want string", props["type"])
	}
	enum := props["enum"].(map[string]any)["enum"].([]any)
	if len(enum) != 1 || enum[0] != "a" {
		t.Fatalf("enum = %#v, want duplicate and null stripped", enum)
	}
}

func TestFreebuffNormalizeRequestPayloadStripsUnsupportedReasoning(t *testing.T) {
	out, err := FreebuffNormalizeRequestPayload([]byte(`{
		"model": "alias",
		"messages": [],
		"reasoning_effort": "high"
	}`), "upstage/solar-pro4")
	if err != nil {
		t.Fatalf("FreebuffNormalizeRequestPayload() error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("unmarshal normalized payload: %v", err)
	}
	if _, exists := decoded["reasoning_effort"]; exists {
		t.Fatalf("reasoning_effort survived for a model without reasoning support: %s", out)
	}
}

func TestFreebuffClampEffortMediumOnThreeStepLadder(t *testing.T) {
	got, supported := FreebuffClampEffort("z-ai/glm-5.3-flash", "medium")
	if !supported {
		t.Fatal("expected z-ai/glm-5.3-flash to support reasoning effort")
	}
	if got != "high" {
		t.Fatalf("FreebuffClampEffort(glm, medium) = %q, want high", got)
	}

	got, supported = FreebuffClampEffort("deepseek/deepseek-v4-flash", "minimal")
	if !supported || got != "low" {
		t.Fatalf("FreebuffClampEffort(deepseek, minimal) = (%q, %v), want (low, true)", got, supported)
	}

	got, supported = FreebuffClampEffort("meta/muse-spark-1.2-contributor", "max")
	if !supported || got != "xhigh" {
		t.Fatalf("FreebuffClampEffort(muse-spark, max) = (%q, %v), want (xhigh, true)", got, supported)
	}
}

func TestFreebuffNormalizeSchemaRefSiblingsCyclesPrecisionAndDepth(t *testing.T) {
	input := []byte(`{
		"model": "z-ai/glm-5.3-flash",
		"messages": [],
		"tools": [{
			"type": "function",
			"function": {
				"name": "complex",
				"parameters": {
					"type": "object",
					"$defs": {
						"BigInt": {"type": "integer", "maximum": 9007199254740993},
						"Node": {
							"type": "object",
							"properties": {
								"val": {"$ref": "#/$defs/BigInt", "description": "big value"},
								"next": {"$ref": "#/$defs/Node", "description": "next node"}
							}
						}
					},
					"properties": {
						"root": {"$ref": "#/$defs/Node", "description": "root node"},
						"deep": {
							"type": "object",
							"properties": {
								"a": {"type": "object", "properties": {
									"b": {"type": "object", "properties": {
										"c": {"type": "object", "properties": {
											"d": {"type": "object", "properties": {
												"e": {"type": "object", "properties": {
													"leaf": {"$ref": "#/$defs/BigInt", "description": "deep leaf"}
												}}
											}}
										}}
									}}
								}}
							}
						}
					}
				}
			}
		}]
	}`)

	out, err := FreebuffNormalizeRequestPayload(input, "z-ai/glm-5.3-flash")
	if err != nil {
		t.Fatalf("FreebuffNormalizeRequestPayload() error = %v", err)
	}
	outStr := string(out)
	if strings.Contains(outStr, `"$ref"`) {
		t.Fatalf("normalized payload still contains dangling $ref: %s", outStr)
	}
	if strings.Contains(outStr, `"$defs"`) {
		t.Fatalf("normalized payload still contains $defs: %s", outStr)
	}
	if !strings.Contains(outStr, `9007199254740993`) {
		t.Fatalf("64-bit integer precision lost in normalized payload: %s", outStr)
	}

	decoder := json.NewDecoder(bytes.NewReader(out))
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	params := decoded["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	props := params["properties"].(map[string]any)

	root := props["root"].(map[string]any)
	if root["description"] != "root node" {
		t.Fatalf("root sibling description lost: %#v", root)
	}
	rootProps := root["properties"].(map[string]any)
	val := rootProps["val"].(map[string]any)
	if val["type"] != "integer" || val["description"] != "big value" {
		t.Fatalf("val = %#v, want resolved integer with sibling description", val)
	}
	if val["maximum"] != json.Number("9007199254740993") {
		t.Fatalf("val.maximum = %#v (%T), want json.Number(9007199254740993)", val["maximum"], val["maximum"])
	}
	next := rootProps["next"].(map[string]any)
	if _, hasRef := next["$ref"]; hasRef {
		t.Fatalf("cyclic next still carries $ref: %#v", next)
	}
	if next["description"] != "next node" {
		t.Fatalf("cyclic next lost sibling description: %#v", next)
	}

	// Verify deeply nested leaf beyond old maxDepth=12 still resolved $ref.
	deep := props["deep"].(map[string]any)["properties"].(map[string]any)["a"].(map[string]any)["properties"].(map[string]any)["b"].(map[string]any)["properties"].(map[string]any)["c"].(map[string]any)["properties"].(map[string]any)["d"].(map[string]any)["properties"].(map[string]any)["e"].(map[string]any)["properties"].(map[string]any)["leaf"].(map[string]any)
	if deep["type"] != "integer" || deep["description"] != "deep leaf" {
		t.Fatalf("deep leaf = %#v, want resolved integer with sibling description", deep)
	}
}

func TestFreebuffReadResponseBodyDecodesGzip(t *testing.T) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write([]byte(`{"status":"active"}`)); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	resp := &http.Response{
		Header: http.Header{"Content-Encoding": []string{"gzip"}},
		Body:   io.NopCloser(bytes.NewReader(buf.Bytes())),
	}
	body, err := FreebuffReadResponseBody(resp, 1<<20)
	if err != nil {
		t.Fatalf("FreebuffReadResponseBody() error = %v", err)
	}
	if string(body) != `{"status":"active"}` {
		t.Fatalf("body = %q, want decoded gzip payload", body)
	}

	plain := &http.Response{
		Header: http.Header{},
		Body:   io.NopCloser(strings.NewReader("plain")),
	}
	body, err = FreebuffReadResponseBody(plain, 1<<20)
	if err != nil || string(body) != "plain" {
		t.Fatalf("plain body = %q, err = %v", body, err)
	}

	emptyGzip := &http.Response{
		Header: http.Header{"Content-Encoding": []string{"gzip"}},
		Body:   io.NopCloser(bytes.NewReader(nil)),
	}
	body, err = FreebuffReadResponseBody(emptyGzip, 1<<20)
	if err != nil || len(body) != 0 {
		t.Fatalf("empty gzip body = %q, err = %v, want empty nil err", body, err)
	}

	corruptGzip := &http.Response{
		Header: http.Header{"Content-Encoding": []string{"gzip"}},
		Body:   io.NopCloser(strings.NewReader("not-valid-gzip-bytes")),
	}
	if _, err := FreebuffReadResponseBody(corruptGzip, 1<<20); err == nil {
		t.Fatal("expected error for corrupt gzip response body")
	}
}

func TestFreebuffCorruptGzipTrailerIsNotSuccessful(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte(`{"error":"partial"}`)); err != nil {
		t.Fatal(err)
	}
	if errClose := gz.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	wire := buf.Bytes()
	wire[len(wire)-8] ^= 1
	resp := &http.Response{Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(bytes.NewReader(wire))}
	if _, err := FreebuffReadResponseBody(resp, 1024); err == nil {
		t.Fatal("corrupt gzip trailer was accepted")
	}
}
