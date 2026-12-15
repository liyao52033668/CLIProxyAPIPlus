package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAuthUnavailableBlockingSummary_Unwrapping(t *testing.T) {
	base := newAuthUnavailableErrorWithSummary("temporary overload (1), quota cooldown (2)")

	if got := AuthUnavailableBlockingSummary(base); got != "temporary overload (1), quota cooldown (2)" {
		t.Fatalf("direct summary = %q", got)
	}

	var coreErr *Error
	if !errors.As(base, &coreErr) || coreErr == nil || coreErr.Code != "auth_unavailable" {
		t.Fatalf("errors.As(*Error) = %#v, want auth_unavailable", coreErr)
	}

	wrappedSingle := fmt.Errorf("select failed: %w", base)
	if got := AuthUnavailableBlockingSummary(wrappedSingle); got != "temporary overload (1), quota cooldown (2)" {
		t.Fatalf("fmt.Errorf wrapped summary = %q", got)
	}

	wrappedJoined := errors.Join(errors.New("first error"), base)
	if got := AuthUnavailableBlockingSummary(wrappedJoined); got != "temporary overload (1), quota cooldown (2)" {
		t.Fatalf("errors.Join wrapped summary = %q", got)
	}

	if got := AuthUnavailableBlockingSummary(errors.New("unrelated")); got != "" {
		t.Fatalf("unrelated error summary = %q, want empty", got)
	}
	if got := AuthUnavailableBlockingSummary(newAuthUnavailableErrorWithSummary("   ")); got != "" {
		t.Fatalf("blank summary = %q, want empty", got)
	}
}

func TestIsTemporaryOverloadCandidate_CanonicalModelFallback(t *testing.T) {
	now := time.Now()
	candidate := &Auth{
		ID:       "auth-overload",
		Provider: "claude",
		ModelStates: map[string]*ModelState{
			"claude-opus-4-6": {
				Unavailable:    true,
				NextRetryAfter: now.Add(2 * time.Minute),
				LastError: &Error{
					HTTPStatus: http.StatusServiceUnavailable,
					Message:    "overloaded_error",
				},
			},
		},
	}

	if !isTemporaryOverloadCandidate(candidate, "claude-opus-4-6(high)") {
		t.Fatalf("expected suffixed model to fall back to canonicalModelKey")
	}

	var counts unavailableReasonCounts
	counts.recordCandidate(candidate, "claude-opus-4-6(high)", now)
	if counts.temporaryOverload != 1 || counts.other != 0 {
		t.Fatalf("counts = %+v, want temporaryOverload=1, other=0", counts)
	}
}

func TestUnavailableReasonSummary_WiredIntoSelectorConductorAndScheduler(t *testing.T) {
	now := time.Now()
	overloadAuth := &Auth{
		ID:       "auth-overload",
		Provider: "claude",
		ModelStates: map[string]*ModelState{
			"claude-opus-4-6": {
				Unavailable:    true,
				NextRetryAfter: now.Add(2 * time.Minute),
				LastError: &Error{
					HTTPStatus: http.StatusServiceUnavailable,
					Message:    "temporarily unavailable",
				},
			},
		},
	}
	cooldownAuth := &Auth{
		ID:       "auth-cooldown",
		Provider: "claude",
		ModelStates: map[string]*ModelState{
			"claude-opus-4-6": {
				Unavailable:    true,
				NextRetryAfter: now.Add(5 * time.Minute),
				Quota: QuotaState{
					Exceeded:      true,
					NextRecoverAt: now.Add(5 * time.Minute),
				},
			},
		},
	}
	unauthAuth := &Auth{
		ID: "auth-unauth", Provider: "claude", Status: StatusError, Unavailable: true,
		LastError: &Error{HTTPStatus: http.StatusUnauthorized, Message: "invalid_api_key"},
	}

	auths := []*Auth{overloadAuth, cooldownAuth, unauthAuth}
	wantSubstrings := []string{
		"temporary overload (1)",
		"quota cooldown (1)",
		"unauthorized (1)",
	}

	// 1. Selector path (getAvailableAuths)
	_, errSel := getAvailableAuths(auths, "claude", "claude-opus-4-6(high)", now)
	if errSel == nil {
		t.Fatal("getAvailableAuths unexpectedly succeeded")
	}
	selSummary := AuthUnavailableBlockingSummary(errSel)
	for _, want := range wantSubstrings {
		if !strings.Contains(selSummary, want) {
			t.Fatalf("selector summary = %q, missing %q", selSummary, want)
		}
	}

	// 2. Conductor path (availableAuthsForRouteModel)
	mgr := NewManager(nil, nil, nil)
	_, errCond := mgr.availableAuthsForRouteModel(auths, "claude", "claude-opus-4-6(high)", now)
	if errCond == nil {
		t.Fatal("availableAuthsForRouteModel unexpectedly succeeded")
	}
	condSummary := AuthUnavailableBlockingSummary(errCond)
	for _, want := range wantSubstrings {
		if !strings.Contains(condSummary, want) {
			t.Fatalf("conductor summary = %q, missing %q", condSummary, want)
		}
	}

	// 3. Single-provider scheduler path (modelScheduler.unavailableErrorLocked)
	registerSchedulerModels(t, "claude", "claude-opus-4-6", overloadAuth.ID, cooldownAuth.ID, unauthAuth.ID)
	sched := newAuthScheduler(&RoundRobinSelector{})
	sched.rebuild(auths)
	sched.mu.Lock()
	ps := sched.providers["claude"]
	shard := ps.ensureModelLocked(canonicalModelKey("claude-opus-4-6(high)"), now)
	errShard := shard.unavailableErrorLocked("claude", "claude-opus-4-6(high)", nil)
	errMixed := sched.mixedUnavailableErrorLocked([]string{"claude"}, "claude-opus-4-6(high)", nil)
	sched.mu.Unlock()

	shardSummary := AuthUnavailableBlockingSummary(errShard)
	for _, want := range wantSubstrings {
		if !strings.Contains(shardSummary, want) {
			t.Fatalf("scheduler shard summary = %q, missing %q", shardSummary, want)
		}
	}

	mixedSummary := AuthUnavailableBlockingSummary(errMixed)
	for _, want := range wantSubstrings {
		if !strings.Contains(mixedSummary, want) {
			t.Fatalf("scheduler mixed summary = %q, missing %q", mixedSummary, want)
		}
	}

	// Single blocking reason must not emit a multi-reason summary.
	_, errSingleReason := getAvailableAuths([]*Auth{overloadAuth}, "claude", "claude-opus-4-6(high)", now)
	if got := AuthUnavailableBlockingSummary(errSingleReason); got != "" {
		t.Fatalf("single-reason summary = %q, want empty", got)
	}
}
