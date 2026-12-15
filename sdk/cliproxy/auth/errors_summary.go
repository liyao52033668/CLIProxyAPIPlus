package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// unavailableReasonCounts tracks aggregate, account-agnostic blocking reasons
// across unavailable candidates when credential selection fails.
type unavailableReasonCounts struct {
	temporaryOverload int
	quotaCooldown     int
	unauthorized      int
	other             int
}

// recordCandidate classifies the active blocking reason of one candidate using
// the same availability semantics as selection, without exposing account IDs.
func (c *unavailableReasonCounts) recordCandidate(candidate *Auth, model string, now time.Time) {
	if c == nil || candidate == nil {
		return
	}
	if candidate.Disabled || candidate.Status == StatusDisabled {
		return
	}
	if hasUnauthorizedAuthFailure(candidate) {
		c.unauthorized++
		return
	}
	if exp, ok := candidate.AccessTokenExpirationTime(); ok && !exp.IsZero() && !exp.After(now) {
		c.other++
		return
	}
	blocked, reason, next := isAuthBlockedForModel(candidate, model, now)
	if !blocked {
		return
	}
	if reason == blockReasonCooldown {
		c.quotaCooldown++
		return
	}
	if reason == blockReasonDisabled {
		return
	}
	if !next.IsZero() && next.After(now) && isTemporaryOverloadCandidate(candidate, model) {
		c.temporaryOverload++
		return
	}
	c.other++
}

// isTemporaryOverloadCandidate reports whether the candidate's recorded error
// indicates transient overload rather than quota/auth failures.
func isTemporaryOverloadCandidate(candidate *Auth, model string) bool {
	if candidate == nil {
		return false
	}
	if model != "" && len(candidate.ModelStates) > 0 {
		state, ok := candidate.ModelStates[model]
		if !ok || state == nil {
			baseModel := canonicalModelKey(model)
			if baseModel != "" && baseModel != model {
				state, ok = candidate.ModelStates[baseModel]
			}
		}
		if ok && state != nil && state.LastError != nil {
			return isTemporaryOverloadErrorText(state.LastError)
		}
	}
	return isTemporaryOverloadErrorText(candidate.LastError)
}

func isTemporaryOverloadErrorText(err *Error) bool {
	if err == nil {
		return false
	}
	if err.HTTPStatus == http.StatusServiceUnavailable || err.HTTPStatus == http.StatusTooManyRequests {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(err.Message))
	return strings.Contains(lower, "overload") ||
		strings.Contains(lower, "temporarily unavailable") ||
		strings.Contains(lower, "capacity") ||
		strings.Contains(lower, "service unavailable")
}

// summary returns an account-agnostic breakdown only when multiple distinct
// blocking reasons coexist.
func (c unavailableReasonCounts) summary() string {
	parts := make([]string, 0, 4)
	if c.temporaryOverload > 0 {
		parts = append(parts, fmt.Sprintf("temporary overload (%d)", c.temporaryOverload))
	}
	if c.quotaCooldown > 0 {
		parts = append(parts, fmt.Sprintf("quota cooldown (%d)", c.quotaCooldown))
	}
	if c.unauthorized > 0 {
		parts = append(parts, fmt.Sprintf("unauthorized (%d)", c.unauthorized))
	}
	if c.other > 0 {
		parts = append(parts, fmt.Sprintf("other (%d)", c.other))
	}
	if len(parts) < 2 {
		return ""
	}
	return strings.Join(parts, ", ")
}

// authUnavailableError carries an account-agnostic blocking summary alongside
// the standard auth_unavailable Error so handlers can enrich 503 responses.
type authUnavailableError struct {
	base            *Error
	blockingSummary string
}

func (e *authUnavailableError) Error() string {
	if e == nil || e.base == nil {
		return ""
	}
	return e.base.Error()
}

func (e *authUnavailableError) StatusCode() int {
	if e == nil || e.base == nil {
		return 0
	}
	return e.base.StatusCode()
}

func (e *authUnavailableError) IsRequestScoped() bool {
	return e != nil && e.base != nil && e.base.IsRequestScoped()
}

// As exposes the wrapped *Error to errors.As without unwrapping the summary.
func (e *authUnavailableError) As(target any) bool {
	if e == nil {
		return false
	}
	if t, ok := target.(**Error); ok {
		*t = e.base
		return true
	}
	return false
}

// AuthUnavailableBlockingSummary returns the aggregate blocking reason summary
// attached to an auth_unavailable error when multiple blocking causes coexist.
func AuthUnavailableBlockingSummary(err error) string {
	var target *authUnavailableError
	if errors.As(err, &target) && target != nil {
		return strings.TrimSpace(target.blockingSummary)
	}
	return ""
}

func newAuthUnavailableErrorWithSummary(summary string) error {
	base := &Error{Code: "auth_unavailable", Message: "no auth available"}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return base
	}
	return &authUnavailableError{base: base, blockingSummary: summary}
}
