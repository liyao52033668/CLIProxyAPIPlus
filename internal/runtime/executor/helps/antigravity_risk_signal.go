package helps

import (
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
)

// AntigravityRiskClass categorizes an upstream Antigravity response by the kind
// of risk-control signal it carries. The classes mirror the enforcement surface
// of the Antigravity client: account suspension, terms-of-service violation,
// per-user/quota throttling, and Gemini content filtering. The distinction
// matters because the appropriate reaction differs sharply: suspension/TOS are
// account-state problems (rotate away / deactivate), quota is transient (cool
// down), and a content filter is a property of the *request content*, not the
// account — it must never cool or disable the credential.
type AntigravityRiskClass int

const (
	// AntigravityRiskNone means no recognized risk-control signal.
	AntigravityRiskNone AntigravityRiskClass = iota
	// AntigravityRiskTOSViolation is a terminal 403 TOS_VIOLATION.
	AntigravityRiskTOSViolation
	// AntigravityRiskSuspension is an account/service suspension enforcement.
	AntigravityRiskSuspension
	// AntigravityRiskQuota is a 429 / RESOURCE_EXHAUSTED throttle.
	AntigravityRiskQuota
	// AntigravityRiskContentFilter is a Gemini content filter on the response
	// (prohibited content, blocklist, recitation, safety). Account-neutral.
	AntigravityRiskContentFilter
)

func (c AntigravityRiskClass) String() string {
	switch c {
	case AntigravityRiskTOSViolation:
		return "tos_violation"
	case AntigravityRiskSuspension:
		return "suspension"
	case AntigravityRiskQuota:
		return "quota"
	case AntigravityRiskContentFilter:
		return "content_filter"
	default:
		return "none"
	}
}

// AccountNeutral reports whether a class describes a request/content problem
// rather than an account-state problem, and therefore must not penalize the
// credential (no cooldown, no deactivation).
func (c AntigravityRiskClass) AccountNeutral() bool {
	return c == AntigravityRiskContentFilter
}

// antigravityContentFilterFinishReasons is the set of Gemini finishReason values
// that indicate the response was filtered rather than completed normally.
var antigravityContentFilterFinishReasons = map[string]struct{}{
	"PROHIBITED_CONTENT":       {},
	"BLOCKLIST":                {},
	"RECITATION":               {},
	"SAFETY":                   {},
	"SPII":                     {},
	"IMAGE_PROHIBITED_CONTENT": {},
	"IMAGE_RECITATION":         {},
	"IMAGE_SAFETY":             {},
}

// IsAntigravityContentFilterFinishReason reports whether a finishReason marks a
// content-filtered response.
func IsAntigravityContentFilterFinishReason(finishReason string) bool {
	if finishReason == "" {
		return false
	}
	_, ok := antigravityContentFilterFinishReasons[strings.ToUpper(strings.TrimSpace(finishReason))]
	return ok
}

// AntigravitySuspension captures a parsed account/service suspension enforcement
// from a 403 PERMISSION_DENIED body.
type AntigravitySuspension struct {
	EnforcementID string
	Reason        string
}

// antigravitySuspensionReasons are the ErrorInfo reasons that denote an account
// or service suspension (as opposed to a TOS_VIOLATION, which has its own path).
var antigravitySuspensionReasons = map[string]struct{}{
	"SERVICE_SUSPENDED": {},
	"ACCOUNT_SUSPENDED": {},
	"USER_SUSPENDED":    {},
	"ACCOUNT_DISABLED":  {},
}

// antigravityBodyIsForbidden reports whether an error body is a 403/gRPC
// PERMISSION_DENIED envelope.
func antigravityBodyIsForbidden(body []byte) bool {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	code := int(gjson.GetBytes(body, "error.code").Int())
	status := strings.TrimSpace(gjson.GetBytes(body, "error.status").String())
	isHTTPForbidden := code == http.StatusForbidden && strings.EqualFold(status, "PERMISSION_DENIED")
	isGRPCPermissionDenied := code == 7 && (status == "" || strings.EqualFold(status, "PERMISSION_DENIED"))
	return isHTTPForbidden || isGRPCPermissionDenied
}

// antigravityBodyIsTOSViolation reports whether a 403 body carries an ErrorInfo
// reason=TOS_VIOLATION. It is an internal mirror of the executor's richer
// parser (ParseAntigravityTOSViolation), used only by ClassifyAntigravityRiskSignal
// so this helper carries no dependency back on the executor package.
func antigravityBodyIsTOSViolation(body []byte) bool {
	if !antigravityBodyIsForbidden(body) {
		return false
	}
	details := gjson.GetBytes(body, "error.details")
	if !details.Exists() || !details.IsArray() {
		return false
	}
	for _, detail := range details.Array() {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(detail.Get("reason").String()), "TOS_VIOLATION") {
			return true
		}
	}
	return false
}

// ParseAntigravitySuspension extracts an account/service suspension signature
// from a Google RPC error body. It returns nil for any other shape (including
// TOS_VIOLATION, handled separately, and transient 429s). Detection is
// deliberately narrow: either an ErrorInfo reason in antigravitySuspensionReasons
// or the presence of the service_suspended_enforcement_id metadata key, so it
// does not misfire on ordinary permission errors.
func ParseAntigravitySuspension(body []byte) *AntigravitySuspension {
	if !antigravityBodyIsForbidden(body) {
		return nil
	}
	details := gjson.GetBytes(body, "error.details")
	if !details.Exists() || !details.IsArray() {
		return nil
	}
	for _, detail := range details.Array() {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").String()))
		enforcementID := strings.TrimSpace(detail.Get("metadata.service_suspended_enforcement_id").String())
		_, reasonMatch := antigravitySuspensionReasons[reason]
		if !reasonMatch && enforcementID == "" {
			continue
		}
		return &AntigravitySuspension{
			EnforcementID: enforcementID,
			Reason:        reason,
		}
	}
	return nil
}

// ClassifyAntigravityRiskSignal maps an upstream response to a risk class. body
// is the (possibly empty) error/response body; finishReason is the Gemini
// candidate finishReason when known (empty otherwise). Precedence: a 403
// enforcement body (TOS/suspension) first, then 429 quota, then a content-filter
// finishReason.
func ClassifyAntigravityRiskSignal(statusCode int, body []byte, finishReason string) AntigravityRiskClass {
	if statusCode == http.StatusForbidden || antigravityBodyIsForbidden(body) {
		if antigravityBodyIsTOSViolation(body) {
			return AntigravityRiskTOSViolation
		}
		if ParseAntigravitySuspension(body) != nil {
			return AntigravityRiskSuspension
		}
	}
	if statusCode == http.StatusTooManyRequests {
		return AntigravityRiskQuota
	}
	if IsAntigravityContentFilterFinishReason(finishReason) {
		return AntigravityRiskContentFilter
	}
	return AntigravityRiskNone
}

// antigravityRiskCounters accumulates per-credential risk-signal counts for
// observability (atomic counters) so recording never blocks the request path.
// Entries idle for longer than antigravityRiskCounterIdleTTL are evicted so the
// map stays bounded as credentials come and go; a credential that returns
// simply restarts counting from zero, which is acceptable for observability.
const antigravityRiskCounterIdleTTL = 30 * time.Minute

var antigravityRiskCounters = newIdleCache[antigravityRiskCounterKey, *int64](antigravityRiskCounterIdleTTL)

type antigravityRiskCounterKey struct {
	authID string
	class  AntigravityRiskClass
}

// RecordAntigravityRiskSignal increments the per-credential counter for class.
// It is a no-op for AntigravityRiskNone.
func RecordAntigravityRiskSignal(authID string, class AntigravityRiskClass) {
	if class == AntigravityRiskNone {
		return
	}
	v := antigravityRiskCounters.load(antigravityRiskCounterKey{authID: authID, class: class}, func() *int64 { return new(int64) })
	atomic.AddInt64(v, 1)
}

// AntigravityRiskSignalCount returns the recorded count for a credential/class.
func AntigravityRiskSignalCount(authID string, class AntigravityRiskClass) int64 {
	if v, ok := antigravityRiskCounters.peek(antigravityRiskCounterKey{authID: authID, class: class}); ok {
		return atomic.LoadInt64(v)
	}
	return 0
}
