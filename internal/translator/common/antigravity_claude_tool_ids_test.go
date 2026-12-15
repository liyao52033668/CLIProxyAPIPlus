package common

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestEnsureAntigravityClaudeFunctionCallIDs_SkipsNonClaudeAndCompleteIDs(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"search","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"search","response":{}}}]}]}}`)

	out, changed := EnsureAntigravityClaudeFunctionCallIDs("gemini-2.5-pro", payload)
	if changed || string(out) != string(payload) {
		t.Fatalf("expected non-Claude model to be untouched, changed=%v", changed)
	}

	complete := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call_existing","name":"search","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"call_existing","name":"search","response":{}}}]}]}}`)
	outComplete, changedComplete := EnsureAntigravityClaudeFunctionCallIDs("claude-sonnet-4-6", complete)
	if changedComplete || string(outComplete) != string(complete) {
		t.Fatalf("expected payload with all IDs to remain untouched, changed=%v", changedComplete)
	}
}

func TestEnsureAntigravityClaudeFunctionCallIDs_PairsByNameAndSkipsUsedSyntheticIDs(t *testing.T) {
	payload := []byte(`{
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call_1", "name": "already_named", "args": {}}},
						{"functionCall": {"name": "alpha", "args": {}}},
						{"function_call": {"name": "beta", "args": {}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"functionResponse": {"id": "call_1", "name": "already_named", "response": {}}},
						{"function_response": {"name": "beta", "response": {}}},
						{"functionResponse": {"name": "alpha", "response": {}}}
					]
				}
			]
		}
	}`)

	out, changed := EnsureAntigravityClaudeFunctionCallIDs("claude-opus-4-6", payload)
	if !changed {
		t.Fatal("expected payload to be modified")
	}

	alphaCallID := gjson.GetBytes(out, "request.contents.0.parts.1.functionCall.id").String()
	betaCallID := gjson.GetBytes(out, "request.contents.0.parts.2.function_call.id").String()
	betaRespID := gjson.GetBytes(out, "request.contents.1.parts.1.function_response.id").String()
	alphaRespID := gjson.GetBytes(out, "request.contents.1.parts.2.functionResponse.id").String()

	if alphaCallID == "" || betaCallID == "" {
		t.Fatalf("expected non-empty synthetic IDs, got alpha=%q beta=%q", alphaCallID, betaCallID)
	}
	if alphaCallID == "call_1" || betaCallID == "call_1" || alphaCallID == betaCallID {
		t.Fatalf("expected unique synthetic IDs distinct from call_1, got alpha=%q beta=%q", alphaCallID, betaCallID)
	}
	if alphaCallID != alphaRespID {
		t.Fatalf("alpha call/response IDs mismatch: %q vs %q", alphaCallID, alphaRespID)
	}
	if betaCallID != betaRespID {
		t.Fatalf("beta call/response IDs mismatch: %q vs %q", betaCallID, betaRespID)
	}
}

func TestEnsureAntigravityClaudeFunctionCallIDs_NeverEmitsDuplicateCallIDs(t *testing.T) {
	// Exchange 1 already owns tool_use id "shared_id".
	// Exchange 2 has an ID-less functionCall paired with a functionResponse carrying "shared_id".
	// Repair MUST NOT copy "shared_id" onto Exchange 2's functionCall (duplicate tool_use.id -> 400).
	payload := []byte(`{
		"request": {
			"contents": [
				{"role": "model", "parts": [{"functionCall": {"id": "shared_id", "name": "read", "args": {}}}]},
				{"role": "user", "parts": [{"functionResponse": {"id": "shared_id", "name": "read", "response": {}}}]},
				{"role": "model", "parts": [{"functionCall": {"name": "read", "args": {}}}]},
				{"role": "user", "parts": [{"functionResponse": {"id": "shared_id", "name": "read", "response": {}}}]}
			]
		}
	}`)

	out, changed := EnsureAntigravityClaudeFunctionCallIDs("claude-sonnet-4-6", payload)
	if !changed {
		t.Fatal("expected payload to be modified")
	}

	firstCallID := gjson.GetBytes(out, "request.contents.0.parts.0.functionCall.id").String()
	secondCallID := gjson.GetBytes(out, "request.contents.2.parts.0.functionCall.id").String()
	if firstCallID != "shared_id" {
		t.Fatalf("firstCallID = %q, want shared_id", firstCallID)
	}
	if secondCallID == "" || secondCallID == firstCallID {
		t.Fatalf("secondCallID = %q, must be non-empty and distinct from %q", secondCallID, firstCallID)
	}
}

func TestEnsureAntigravityClaudeFunctionCallIDs_DoesNotGreedilyPairConflictingExplicitIDs(t *testing.T) {
	// In both exact-name (Step 2) and FIFO (Step 3), call[0] (explicit id "id_a") and
	// resp[0] (explicit id "id_b") have conflicting explicit IDs and MUST NOT pair as
	// a no-op; instead, ID-less call[1] should receive "id_b" and ID-less resp[1] should receive "id_a".
	tests := []struct {
		name      string
		call0Name string
		call1Name string
		resp0Name string
		resp1Name string
	}{
		{
			name:      "exact-name step 2",
			call0Name: "search",
			call1Name: "search",
			resp0Name: "search",
			resp1Name: "search",
		},
		{
			name:      "fifo step 3",
			call0Name: "tool_a",
			call1Name: "tool_b",
			resp0Name: "other_x",
			resp1Name: "other_y",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{
				"request": {
					"contents": [
						{
							"role": "model",
							"parts": [
								{"functionCall": {"id": "id_a", "name": "` + tc.call0Name + `", "args": {}}},
								{"functionCall": {"name": "` + tc.call1Name + `", "args": {}}}
							]
						},
						{
							"role": "user",
							"parts": [
								{"functionResponse": {"id": "id_b", "name": "` + tc.resp0Name + `", "response": {}}},
								{"functionResponse": {"name": "` + tc.resp1Name + `", "response": {}}}
							]
						}
					]
				}
			}`)

			out, changed := EnsureAntigravityClaudeFunctionCallIDs("claude-opus-4-6", payload)
			if !changed {
				t.Fatal("expected payload to be modified")
			}

			call0ID := gjson.GetBytes(out, "request.contents.0.parts.0.functionCall.id").String()
			call1ID := gjson.GetBytes(out, "request.contents.0.parts.1.functionCall.id").String()
			resp0ID := gjson.GetBytes(out, "request.contents.1.parts.0.functionResponse.id").String()
			resp1ID := gjson.GetBytes(out, "request.contents.1.parts.1.functionResponse.id").String()

			if call0ID != "id_a" || resp0ID != "id_b" {
				t.Fatalf("explicit IDs mutated: call0=%q resp0=%q", call0ID, resp0ID)
			}
			if call1ID != "id_b" {
				t.Fatalf("call1ID = %q, want id_b", call1ID)
			}
			if resp1ID != "id_a" {
				t.Fatalf("resp1ID = %q, want id_a", resp1ID)
			}
		})
	}
}
