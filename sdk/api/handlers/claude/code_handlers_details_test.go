package claude

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/tidwall/gjson"
)

// TestClaudeErrorKeepsUpstreamDetails keeps error.details reachable for Claude
// Code, which reads details.error_code to decide how to recover.
func TestClaudeErrorKeepsUpstreamDetails(t *testing.T) {
	handler := &ClaudeCodeAPIHandler{}
	msg := &interfaces.ErrorMessage{
		StatusCode: http.StatusNotFound,
		Error:      errors.New(`{"type":"error","error":{"type":"not_found_error","message":"Thread not found","details":{"error_code":"thread_not_found","thread_id":"t-1"}}}`),
	}

	got := handler.toClaudeError(msg)
	if got.Error.Type != "not_found_error" {
		t.Fatalf("error.type = %q, want not_found_error", got.Error.Type)
	}
	if len(got.Error.Details) == 0 {
		t.Fatal("error.details must be preserved")
	}
	if code := gjson.GetBytes(got.Error.Details, "error_code").String(); code != "thread_not_found" {
		t.Fatalf("details.error_code = %q, want thread_not_found", code)
	}
	if id := gjson.GetBytes(got.Error.Details, "thread_id").String(); id != "t-1" {
		t.Fatalf("details.thread_id = %q, want t-1", id)
	}
}

// TestClaudeErrorOmitsDetailsWhenAbsent keeps the envelope unchanged for
// upstream errors that never carried a details object.
func TestClaudeErrorOmitsDetailsWhenAbsent(t *testing.T) {
	handler := &ClaudeCodeAPIHandler{}
	msg := &interfaces.ErrorMessage{
		StatusCode: http.StatusBadRequest,
		Error:      errors.New(`{"error":{"message":"bad","type":"invalid_request_error"}}`),
	}

	body, errMarshal := json.Marshal(handler.toClaudeError(msg))
	if errMarshal != nil {
		t.Fatalf("marshal error: %v", errMarshal)
	}
	if gjson.GetBytes(body, "error.details").Exists() {
		t.Fatalf("details must be omitted when upstream had none: %s", body)
	}
}

// TestClaudeErrorDetailsRejectsNonObject keeps the envelope intact when the
// upstream details value is not an object.
func TestClaudeErrorDetailsRejectsNonObject(t *testing.T) {
	handler := &ClaudeCodeAPIHandler{}
	msg := &interfaces.ErrorMessage{
		StatusCode: http.StatusBadRequest,
		Error:      errors.New(`{"error":{"message":"bad","type":"invalid_request_error","details":"not-an-object"}}`),
	}

	got := handler.toClaudeError(msg)
	if len(got.Error.Details) != 0 {
		t.Fatalf("details = %s, want omitted", got.Error.Details)
	}
	if _, errMarshal := json.Marshal(got); errMarshal != nil {
		t.Fatalf("envelope must stay marshallable: %v", errMarshal)
	}
}
