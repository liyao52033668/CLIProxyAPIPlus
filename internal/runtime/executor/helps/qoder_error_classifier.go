package helps

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// QoderQueueSignal is the structured queue envelope Qoder embeds in HTTP 403
// responses and in HTTP 200 SSE envelopes (code 10605 / isQueued).
type QoderQueueSignal struct {
	Queued            bool
	Code              string
	QueueType         string
	ServiceAvailable  *bool
	RetryAfterSeconds int
	QueueCount        *int
}

var (
	qoderRetryAfterJSONRe   = regexp.MustCompile(`(?i)retryAfterSeconds\D+(\d+)`)
	qoderQueueTypeRe        = regexp.MustCompile(`^p[0-9]$`)
	qoderQueueCode10605Re   = regexp.MustCompile(`(?i)"(?:code|errCode|errorCode)"\s*:\s*"?10605\b|\bRESOURCE_LIMIT\b\s*\(\s*10605\s*\)|"isQueued"\s*:\s*true`)
	qoderSessionDead12153Re = regexp.MustCompile(`(?i)"(?:code|errCode|errorCode)"\s*:\s*"?12153\b|\(\s*12153\s*\)`)
	qoderProviderErrRe      = regexp.MustCompile(`(?i)"(?:code|type)"\s*:\s*"provider_error"`)
	qoderCannotFindRe       = regexp.MustCompile(`(?i)"message"\s*:\s*"cannot find model"`)
	qoderQuota112Re         = regexp.MustCompile(`(?i)"code"\s*:\s*"?112\b`)
	qoderQuota110Re         = regexp.MustCompile(`(?i)"code"\s*:\s*"?110\b|Billing daily count exceeded`)
	qoderMaxTokensRangeRe   = regexp.MustCompile(`(?i)Range of max_tokens should be \[1,\s*(\d+)\]`)
	qoderImageConvertRe     = regexp.MustCompile(`(?i)image[ _-]+conversion[ _-]+(?:timeout|timed[ _-]+out)`)
)

var qoderContentPolicyMarkers = []string{
	"DataInspectionFailed",
	"inappropriate content",
	"input text data may contain",
	"ContentFilter",
	"SensitiveContent",
}

var qoderRequestFaultMarkers = []string{
	"invalid_parameter_error",
	"invalid_request_error",
	`"Range of `,
}

var qoderSessionDeadMarkers = []string{
	"token_expire",
	"offline user session not found",
	"login expired",
}

// ParseQoderQueueSignal extracts the queue fields from a nested Qoder error
// payload. Detail strings may themselves contain JSON strings (message/body/data),
// so the walker follows string values that parse as JSON.
func ParseQoderQueueSignal(detail string) (QoderQueueSignal, bool) {
	var out QoderQueueSignal
	if strings.TrimSpace(detail) == "" {
		return out, false
	}
	found := map[string]any{}
	pending := []any{detail}
	for depth := 0; depth < 16 && len(pending) > 0; depth++ {
		value := pending[0]
		pending = pending[1:]
		switch v := value.(type) {
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				var decoded any
				if errDecode := json.Unmarshal([]byte(trimmed), &decoded); errDecode == nil {
					pending = append(pending, decoded)
					continue
				}
			}
		case map[string]any:
			for _, key := range []string{"code", "isQueued", "queueType", "queueCount", "retryAfterSeconds", "serviceAvailable"} {
				if val, ok := v[key]; ok {
					found[key] = val
				}
			}
			for _, key := range []string{"body", "message", "error", "data", "details", "detail"} {
				if val, ok := v[key]; ok {
					switch val.(type) {
					case map[string]any, []any, string:
						pending = append(pending, val)
					}
				}
			}
		case []any:
			for _, item := range v {
				switch item.(type) {
				case map[string]any, []any, string:
					pending = append(pending, item)
				}
			}
		}
	}

	code := strings.TrimSpace(fmt.Sprint(found["code"]))
	if found["code"] == nil {
		code = ""
	}
	isQueued := false
	if val, ok := found["isQueued"].(bool); ok {
		isQueued = val
	}
	if code != "10605" && !isQueued {
		// Fall back to structured/keyed markers for truncated or escaped payloads.
		unescaped := strings.ReplaceAll(detail, `\`, "")
		if !qoderQueueCode10605Re.MatchString(unescaped) {
			return out, false
		}
		if code == "" {
			code = "10605"
		}
		isQueued = true
	}
	out.Queued = true
	out.Code = code
	if rawType, ok := found["queueType"].(string); ok && qoderQueueTypeRe.MatchString(rawType) {
		out.QueueType = rawType
	}
	if out.QueueType == "" {
		out.QueueType = "unknown"
	}
	if val, ok := found["serviceAvailable"].(bool); ok {
		copyVal := val
		out.ServiceAvailable = &copyVal
	}
	if val, ok := qoderIntValue(found["retryAfterSeconds"]); ok && val >= 0 && val <= 86400 {
		out.RetryAfterSeconds = val
	} else if match := qoderRetryAfterJSONRe.FindStringSubmatch(strings.ReplaceAll(detail, `\`, "")); len(match) == 2 {
		if val, errConv := strconv.Atoi(match[1]); errConv == nil && val >= 0 && val <= 86400 {
			out.RetryAfterSeconds = val
		}
	}
	if val, ok := qoderIntValue(found["queueCount"]); ok && val >= 0 && val <= 86400 {
		out.QueueCount = &val
	}
	return out, true
}

func qoderIntValue(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	default:
		return 0, false
	}
}

// IsQoderModelRejection reports the explicit provider model-resolution error
// ("provider_error" / "Cannot find model"). It is a deterministic request fault.
func IsQoderModelRejection(status int, detail string) bool {
	if status != http.StatusBadRequest && status != http.StatusNotFound {
		return false
	}
	normalized := strings.ReplaceAll(detail, `\`, "")
	if qoderProviderErrRe.MatchString(normalized) && qoderCannotFindRe.MatchString(normalized) {
		return true
	}
	var decoded any
	if errDecode := json.Unmarshal([]byte(strings.TrimSpace(detail)), &decoded); errDecode == nil {
		return qoderModelRejectionFromAny(decoded, 0)
	}
	return false
}

func qoderModelRejectionFromAny(value any, depth int) bool {
	if depth > 12 || value == nil {
		return false
	}
	switch v := value.(type) {
	case map[string]any:
		code := strings.ToLower(strings.TrimSpace(fmt.Sprint(v["code"])))
		typ := strings.ToLower(strings.TrimSpace(fmt.Sprint(v["type"])))
		msg := strings.ToLower(strings.TrimSpace(fmt.Sprint(v["message"])))
		if msg == "<nil>" {
			msg = ""
		}
		if (code == "provider_error" || typ == "provider_error") && strings.Contains(msg, "cannot find model") {
			return true
		}
		for _, item := range v {
			if qoderModelRejectionFromAny(item, depth+1) {
				return true
			}
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var decoded any
			if errDecode := json.Unmarshal([]byte(trimmed), &decoded); errDecode == nil {
				return qoderModelRejectionFromAny(decoded, depth+1)
			}
		}
	case []any:
		for _, item := range v {
			if qoderModelRejectionFromAny(item, depth+1) {
				return true
			}
		}
	}
	return false
}

// IsQoderContentPolicyRejected reports a deterministic content-safety refusal.
func IsQoderContentPolicyRejected(detail string) bool {
	for _, marker := range qoderContentPolicyMarkers {
		if strings.Contains(detail, marker) {
			return true
		}
	}
	return false
}

// IsQoderRequestFault reports deterministic request-shape errors where rotating
// credentials cannot change the result.
func IsQoderRequestFault(status int, detail string) bool {
	if status == http.StatusRequestEntityTooLarge || IsQoderModelRejection(status, detail) || IsQoderContentPolicyRejected(detail) {
		return true
	}
	for _, marker := range qoderRequestFaultMarkers {
		if strings.Contains(detail, marker) {
			return true
		}
	}
	return false
}

// IsQoderSessionDead reports upstream markers that mean the credential session
// is gone and requires re-login or refresh.
func IsQoderSessionDead(detail string) bool {
	if strings.TrimSpace(detail) == "" {
		return false
	}
	low := strings.ToLower(detail)
	for _, marker := range qoderSessionDeadMarkers {
		if strings.Contains(low, marker) {
			return true
		}
	}
	unescaped := strings.ReplaceAll(detail, `\`, "")
	return qoderSessionDead12153Re.MatchString(unescaped)
}

// IsQoderLoginExpiredResponse extends the legacy 403/code-105 check with the
// session-dead markers observed on inference/model-list responses.
func IsQoderLoginExpiredResponse(statusCode int, body []byte) bool {
	detail := string(body)
	if IsQoderSessionDead(detail) {
		return true
	}
	if statusCode != http.StatusForbidden {
		return false
	}
	if strings.TrimSpace(gjsonGetString(detail, "code")) == "105" ||
		strings.TrimSpace(gjsonGetString(detail, "error.code")) == "105" {
		return true
	}
	message := strings.TrimSpace(gjsonGetString(detail, "message"))
	if message == "" {
		message = detail
	}
	return strings.Contains(strings.ToLower(message), "login expired")
}

func gjsonGetString(raw, path string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !gjson.Valid(trimmed) {
		return ""
	}
	res := gjson.Get(trimmed, path)
	if !res.Exists() || res.Type == gjson.Null {
		return ""
	}
	return res.String()
}

// IsQoderImageConversionTimeout reports the provider image conversion timeout.
func IsQoderImageConversionTimeout(detail string) bool {
	return qoderImageConvertRe.MatchString(detail)
}

// IsQoderFirstTokenTimeout reports an upstream worker first-token timeout.
func IsQoderFirstTokenTimeout(detail string) bool {
	low := strings.ToLower(detail)
	return strings.Contains(low, "first token timeout") ||
		strings.Contains(low, "first_token_timeout") ||
		strings.Contains(low, "upstream timeout")
}

// IsQoderVersionTooLow reports the upstream client-version gate (430).
func IsQoderVersionTooLow(status int, detail string) bool {
	if status == 430 {
		return true
	}
	low := strings.ToLower(detail)
	return strings.Contains(low, "version_too_low") || strings.Contains(low, "version too low")
}

// QoderQuotaCooldown classifies quota-related 403 responses. kind is
// "exhausted" (code 112), "daily" (code 110), or "" when unrelated.
func QoderQuotaCooldown(status int, detail string) (string, time.Duration) {
	if status != http.StatusForbidden && status != http.StatusPaymentRequired {
		return "", 0
	}
	s := strings.ReplaceAll(detail, `\`, "")
	if qoderQuota112Re.MatchString(s) {
		return "exhausted", 30 * time.Minute
	}
	if qoderQuota110Re.MatchString(s) {
		now := time.Now()
		midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
		wait := time.Until(midnight)
		if wait < time.Minute {
			wait = time.Minute
		}
		if wait > 6*time.Hour {
			wait = 6 * time.Hour
		}
		return "daily", wait
	}
	return "", 0
}

// LearnQoderMaxTokensLimit extracts the output token cap from an upstream
// "Range of max_tokens" 400 response.
func LearnQoderMaxTokensLimit(detail string) (int, bool) {
	match := qoderMaxTokensRangeRe.FindStringSubmatch(detail)
	if len(match) != 2 {
		return 0, false
	}
	limit, errConv := strconv.Atoi(match[1])
	if errConv != nil || limit <= 0 {
		return 0, false
	}
	return limit, true
}
