// Package clienterror classifies upstream failures caused by the client request.
package clienterror

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

var requestFaultCodes = map[string]struct{}{
	"cyber_policy":                   {},
	"cyber_policy_violation":         {},
	"bio_policy":                     {},
	"misalignment_policy_violation":  {},
	"content_policy_violation":       {},
	"image_content_policy_violation": {},
	"context_length_exceeded":        {},
	"message_too_big":                {},
	"string_above_max_length":        {},
	"invalid_prompt":                 {},
	"invalid_value":                  {},
	"unsupported_value":              {},
	"invalid_request_error":          {},
	"previous_response_not_found":    {},
}

var requestFaultTypes = map[string]struct{}{
	"invalid_request":       {},
	"invalid_request_error": {},
	"bad_request_error":     {},
	"invalid_prompt":        {},
}

// IsRequestFault reports whether an upstream failure is caused by the request
// and therefore must not rotate or penalize credentials.
func IsRequestFault(status int, err error) bool {
	if status <= 0 && err != nil {
		type statusCoder interface {
			StatusCode() int
		}
		var statusErr statusCoder
		if errors.As(err, &statusErr) && statusErr != nil {
			status = statusErr.StatusCode()
		}
	}
	// Payment and rate-limit statuses are authoritative even when an upstream
	// pairs them with a generic invalid_request_error body. The credential must
	// remain eligible for cooldown and rotation.
	if status == http.StatusPaymentRequired || status == http.StatusTooManyRequests {
		return false
	}
	// DeepSeek reports an invalid API key as 401 with the authentication_error
	// type alongside the same generic code. Preserve that credential failure
	// classification without weakening generic request-fault handling.
	if status == http.StatusUnauthorized && hasAuthenticationErrorBody(err) {
		return false
	}
	// Anthropic reports an exhausted API credit balance as 400 with an
	// invalid_request_error body. Preserve credential cooldown and rotation
	// without weakening generic 400 request-fault handling.
	if IsCreditBalanceTooLow(status, err) {
		return false
	}
	// Model not found indicates a credential-model capability mismatch rather than
	// a caller request error. Preserve rotation and cooldown for the model.
	if hasModelNotFoundErrorBody(err) {
		return false
	}
	if hasRequestFaultBody(err) {
		return true
	}
	if err != nil && IsItemNotPersisted(err.Error()) {
		return true
	}
	if IsDevinContentPolicyError(status, err) {
		return true
	}
	switch status {
	case http.StatusBadRequest,
		http.StatusConflict,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// IsItemNotPersisted matches the upstream 404 raised when a request references a
// response item the upstream never stored because `store` was false. The upstream
// sends this as a plain-text message rather than a JSON body, so it cannot be
// recognized through the structured identifiers above.
//
// The request can only succeed once the client rebuilds it without the stale
// reference, so it is a request fault: rotating credentials cannot help, and the
// client must be told rather than left to retry the same broken input.
func IsItemNotPersisted(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "item with id") &&
		strings.Contains(lower, "not found") &&
		strings.Contains(lower, "items are not persisted when `store` is set to false")
}

// HasModelNotFoundCodeBody reports whether a JSON body carries a structured
// model_not_found (or model_not_found_error) error code.
func HasModelNotFoundCodeBody(body string) bool {
	body = strings.TrimSpace(body)
	// Fast path: skip non-JSON strings without paying for json.Valid.
	if body == "" || body[0] != '{' {
		return false
	}
	if !json.Valid([]byte(body)) {
		return false
	}
	for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
		code := strings.ToLower(strings.TrimSpace(gjson.Get(body, path).String()))
		if code == "model_not_found" || code == "model_not_found_error" {
			return true
		}
	}
	return false
}

func hasModelNotFoundErrorBody(err error) bool {
	if err == nil {
		return false
	}
	return HasModelNotFoundCodeBody(err.Error())
}

// IsCreditBalanceTooLow reports the Anthropic 400 response returned when a
// credential's API credit balance is exhausted. The upstream reports it with an
// invalid_request_error body, so credential cooldown and rotation must survive
// the generic 400 request-fault classification.
func IsCreditBalanceTooLow(status int, err error) bool {
	if status <= 0 && err != nil {
		type statusCoder interface {
			StatusCode() int
		}
		var statusErr statusCoder
		if errors.As(err, &statusErr) && statusErr != nil {
			status = statusErr.StatusCode()
		}
	}
	if status != http.StatusBadRequest || err == nil {
		return false
	}
	return hasCreditBalanceTooLowBody(err)
}

func hasCreditBalanceTooLowBody(err error) bool {
	if err == nil {
		return false
	}
	body := strings.TrimSpace(err.Error())
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var responseBody responseBodyProvider
	if errors.As(err, &responseBody) && responseBody != nil && len(responseBody.ResponseBody()) > 0 {
		body = strings.TrimSpace(string(responseBody.ResponseBody()))
	}
	// Fast path: skip non-JSON strings without paying for json.Valid.
	if body == "" || body[0] != '{' {
		return false
	}
	if !json.Valid([]byte(body)) {
		return false
	}
	for _, path := range []string{"error.message", "message", "response.error.message", "body.error.message"} {
		msg := strings.ToLower(strings.TrimSpace(gjson.Get(body, path).String()))
		if strings.HasPrefix(msg, "your credit balance is too low") {
			return true
		}
	}
	return false
}

// IsDevinContentPolicyError reports whether a 403 error from Devin is a
// prompt content-policy rejection rather than a quota or credential failure.
func IsDevinContentPolicyError(status int, err error) bool {
	if status <= 0 && err != nil {
		type statusCoder interface {
			StatusCode() int
		}
		var statusErr statusCoder
		if errors.As(err, &statusErr) && statusErr != nil {
			status = statusErr.StatusCode()
		}
	}
	if status != http.StatusForbidden || err == nil {
		return false
	}
	if IsDevinContentPolicyText(err.Error()) {
		return true
	}
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var responseBody responseBodyProvider
	if errors.As(err, &responseBody) && responseBody != nil && len(responseBody.ResponseBody()) > 0 {
		return IsDevinContentPolicyText(string(responseBody.ResponseBody()))
	}
	return false
}

// IsDevinContentPolicyText reports whether text describes a Devin
// permission_denied content-policy rejection.
func IsDevinContentPolicyText(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return lower != "" &&
		strings.Contains(lower, "devin upstream error (permission_denied):") &&
		strings.Contains(lower, "blocked by our content policy")
}

func hasAuthenticationErrorBody(err error) bool {
	if err == nil {
		return false
	}
	body := strings.TrimSpace(err.Error())
	// Fast path: skip non-JSON strings without paying for json.Valid.
	if body == "" || body[0] != '{' {
		return false
	}
	if !json.Valid([]byte(body)) {
		return false
	}
	for _, path := range []string{"error.type", "type", "response.error.type", "body.error.type"} {
		if errType := strings.ToLower(strings.TrimSpace(gjson.Get(body, path).String())); errType == "authentication_error" {
			return true
		}
	}
	return false
}

func hasRequestFaultBody(err error) bool {
	if err == nil {
		return false
	}
	body := strings.TrimSpace(err.Error())
	if body == "" || !json.Valid([]byte(body)) {
		return false
	}
	for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
		code := strings.ToLower(strings.TrimSpace(gjson.Get(body, path).String()))
		if _, ok := requestFaultCodes[code]; ok {
			return true
		}
	}
	for _, path := range []string{"error.type", "type", "response.error.type", "body.error.type"} {
		errType := strings.ToLower(strings.TrimSpace(gjson.Get(body, path).String()))
		if _, ok := requestFaultTypes[errType]; ok {
			return true
		}
	}
	return false
}
