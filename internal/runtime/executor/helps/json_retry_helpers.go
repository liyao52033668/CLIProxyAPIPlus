package helps

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var (
	// reGoogleMessageRetryDuration matches human-readable retry hints such as
	// "retry after 30s", "retry in 1m", and "resets in 2m30s".
	reGoogleMessageRetryDuration = regexp.MustCompile(`(?i)\b(?:retry\s+after|retry\s+in|resets?\s+in)\s+(\d+(?:\.\d+)?(?:h|ms|m|s)(?:\d+(?:\.\d+)?(?:ms|m|s))*)\b`)
	// reGoogleMessageLegacySeconds matches legacy numeric seconds forms like "after 30s.".
	reGoogleMessageLegacySeconds = regexp.MustCompile(`after\s+(\d+)s\.?`)
	// reGoogleMessageLegacyHuman matches legacy compound duration forms like "after 1m5s.".
	reGoogleMessageLegacyHuman = regexp.MustCompile(`after\s+((?:\d+h)?(?:\d+m)?(?:\d+s)?)\.?`)
)

// DeleteJSONField removes a top-level or nested JSON field from a payload.
func DeleteJSONField(body []byte, key string) []byte {
	if key == "" || len(body) == 0 {
		return body
	}
	updated, err := sjson.DeleteBytes(body, key)
	if err != nil {
		return body
	}
	return updated
}

// ParseRetryDelay extracts the retry delay from a Google API 429 error response.
func ParseRetryDelay(errorBody []byte) (*time.Duration, error) {
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(errorBody)
	if len(unwrapped) == 0 {
		return nil, fmt.Errorf("no RetryInfo found")
	}

	for _, prefix := range []string{"error", "response.error"} {
		details := gjson.GetBytes(unwrapped, prefix+".details")
		if details.Exists() && details.IsArray() {
			for _, detail := range details.Array() {
				if detail.Get("@type").String() != "type.googleapis.com/google.rpc.RetryInfo" {
					continue
				}
				retryDelay := detail.Get("retryDelay").String()
				if retryDelay == "" {
					continue
				}
				duration, err := time.ParseDuration(retryDelay)
				if err != nil {
					return nil, fmt.Errorf("failed to parse duration")
				}
				return &duration, nil
			}

			for _, detail := range details.Array() {
				if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
					continue
				}
				quotaResetDelay := detail.Get("metadata.quotaResetDelay").String()
				if quotaResetDelay == "" {
					continue
				}
				duration, err := time.ParseDuration(quotaResetDelay)
				if err == nil {
					return &duration, nil
				}
			}
		}

		message := gjson.GetBytes(unwrapped, prefix+".message").String()
		if message != "" {
			if duration := parseGoogleMessageRetryDuration(message, true); duration != nil {
				return duration, nil
			}
		}

		// Scan google.rpc.LocalizedMessage detail messages as a fallback retry hint.
		if details.Exists() && details.IsArray() {
			for _, detail := range details.Array() {
				if detail.Get("@type").String() != "type.googleapis.com/google.rpc.LocalizedMessage" {
					continue
				}
				if duration := parseGoogleMessageRetryDuration(detail.Get("message").String(), true); duration != nil {
					return duration, nil
				}
			}
		}
	}

	return nil, fmt.Errorf("no RetryInfo found")
}

// parseGoogleMessageRetryDuration extracts the first retry duration mentioned in
// a human-readable Google error message.
func parseGoogleMessageRetryDuration(message string, allowZero bool) *time.Duration {
	message = strings.TrimSpace(message)
	if message == "" {
		return nil
	}
	for _, matches := range reGoogleMessageRetryDuration.FindAllStringSubmatch(message, -1) {
		if len(matches) < 2 || matches[1] == "" {
			continue
		}
		duration, errParse := time.ParseDuration(strings.ToLower(matches[1]))
		if errParse != nil {
			continue
		}
		if duration < 0 || (duration == 0 && !allowZero) {
			continue
		}
		d := duration
		return &d
	}
	// Legacy numeric seconds forms like "after 30s." and "after 1m5s".
	lower := strings.ToLower(message)
	if !strings.Contains(lower, "reset after") && !strings.Contains(lower, "retry after") && !strings.Contains(lower, "try again after") {
		return nil
	}
	if matches := reGoogleMessageLegacySeconds.FindStringSubmatch(message); len(matches) > 1 {
		seconds, errAtoi := strconv.Atoi(matches[1])
		if errAtoi == nil {
			duration := time.Duration(seconds) * time.Second
			if duration > 0 || (duration == 0 && allowZero) {
				return &duration
			}
		}
	}
	if matches := reGoogleMessageLegacyHuman.FindStringSubmatch(strings.ToLower(message)); len(matches) > 1 && matches[1] != "" {
		duration, errParse := time.ParseDuration(matches[1])
		if errParse == nil && (duration > 0 || (duration == 0 && allowZero)) {
			return &duration
		}
	}
	return nil
}

// MaxRetryDelayWithHeaders evaluates every applicable retry-delay signal across
// error.*, 0.error.*, and response.error.* payloads (RetryInfo retryDelay,
// ErrorInfo metadata.quotaResetDelay, LocalizedMessage messages, and error
// message durations) plus the HTTP Retry-After header when headers != nil,
// returning the largest valid duration observed without short-circuiting on
// earlier shorter hints.
func MaxRetryDelayWithHeaders(headers http.Header, errorBody []byte, now time.Time) *time.Duration {
	var maxDelay *time.Duration
	observe := func(d time.Duration) {
		if d < 0 {
			return
		}
		if maxDelay == nil || d > *maxDelay {
			val := d
			maxDelay = &val
		}
	}
	observeMessageDurations := func(message string) {
		if strings.TrimSpace(message) == "" {
			return
		}
		for _, matches := range reGoogleMessageRetryDuration.FindAllStringSubmatch(message, -1) {
			if len(matches) < 2 || matches[1] == "" {
				continue
			}
			if duration, errParse := time.ParseDuration(strings.ToLower(matches[1])); errParse == nil {
				observe(duration)
			}
		}
	}

	unwrapped := UnwrapGoogleRPCErrorObjectBytes(errorBody)
	if len(unwrapped) > 0 {
		if gjson.ValidBytes(unwrapped) {
			for _, prefix := range []string{"error", "response.error"} {
				details := gjson.GetBytes(unwrapped, prefix+".details")
				if !details.Exists() || !details.IsArray() {
					continue
				}
				for _, detail := range details.Array() {
					switch strings.TrimSpace(detail.Get("@type").String()) {
					case "type.googleapis.com/google.rpc.RetryInfo":
						if delayStr := strings.TrimSpace(detail.Get("retryDelay").String()); delayStr != "" {
							if duration, errParse := time.ParseDuration(strings.ToLower(delayStr)); errParse == nil {
								observe(duration)
							}
						}
					case "type.googleapis.com/google.rpc.ErrorInfo":
						if delayStr := strings.TrimSpace(detail.Get("metadata.quotaResetDelay").String()); delayStr != "" {
							if duration, errParse := time.ParseDuration(strings.ToLower(delayStr)); errParse == nil {
								observe(duration)
							}
						}
					case "type.googleapis.com/google.rpc.LocalizedMessage":
						observeMessageDurations(detail.Get("message").String())
					}
				}
			}
			for _, msgPath := range []string{"error.message", "response.error.message"} {
				if msgRes := gjson.GetBytes(unwrapped, msgPath); msgRes.Type == gjson.String {
					observeMessageDurations(strings.TrimSpace(msgRes.String()))
				}
			}
		} else {
			observeMessageDurations(strings.TrimSpace(string(unwrapped)))
		}
	}

	if delay := parseRetryAfterHeaderDuration(headers, now, true); delay != nil {
		observe(*delay)
	}
	return maxDelay
}

// UnwrapGoogleRPCErrorObjectBytes unwraps single-element JSON arrays such as
// `[{"error": ...}]` into their object form and returns the input unchanged
// otherwise.
func UnwrapGoogleRPCErrorObjectBytes(body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '[' {
		return trimmed
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil || len(items) != 1 {
		return trimmed
	}
	inner := bytes.TrimSpace(items[0])
	if len(inner) == 0 || inner[0] != '{' {
		return trimmed
	}
	return inner
}

// ParseRetryDelayWithHeaders extracts the retry delay from a Google API 429
// error response body (preserving explicit zero-delay hints used by
// Antigravity), falling back to an HTTP Retry-After header (preserving explicit
// 0-second hints) when the body carries no retry delay hint.
func ParseRetryDelayWithHeaders(headers http.Header, errorBody []byte, now time.Time) (*time.Duration, error) {
	if delay := MaxRetryDelayWithHeaders(headers, errorBody, now); delay != nil {
		return delay, nil
	}
	return ParseRetryDelay(errorBody)
}

// parseRetryAfterHeaderDuration reads the Retry-After header as either a
// positive number of seconds or an HTTP date. When allowZeroSeconds is false a
// non-positive delay is rejected, matching Gemini's positive-only semantics.
func parseRetryAfterHeaderDuration(headers http.Header, now time.Time, allowZeroSeconds bool) *time.Duration {
	if headers == nil {
		return nil
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return nil
	}
	if seconds, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil {
		if seconds < 0 || (seconds == 0 && !allowZeroSeconds) {
			return nil
		}
		d := time.Duration(seconds) * time.Second
		return &d
	}
	if parsed, errHTTP := http.ParseTime(raw); errHTTP == nil {
		if !parsed.After(now) {
			return nil
		}
		d := parsed.Sub(now)
		return &d
	}
	return nil
}
