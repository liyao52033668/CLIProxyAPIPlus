package auth

import (
	"context"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

func TestCredentialGateSurvivesAggregationAndLateSuccess(t *testing.T) {
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	a := &Auth{ID: "gate", Provider: "lobsterai"}
	if _, err := m.Register(ctx, a); err != nil {
		t.Fatal(err)
	}
	seq := m.nextExecutionSeq()
	m.MarkResult(ctx, Result{AuthID: a.ID, Model: "before", Success: true, ExecutionSeq: seq})
	delay := 12 * time.Hour
	m.MarkResult(ctx, Result{AuthID: a.ID, Model: "reported", Error: &Error{HTTPStatus: 402, Message: "balance"}, CredentialScope: true, RetryAfter: &delay, ExecutionSeq: m.nextExecutionSeq()})
	m.MarkResult(ctx, Result{AuthID: a.ID, Model: "before", Success: true, ExecutionSeq: seq})
	snapshot, _ := m.GetByID(a.ID)
	now := time.Now()
	updateAggregatedAvailability(snapshot, now)
	if snapshot.Quota.Reason != "payment_required" {
		t.Fatalf("gate: %+v", snapshot.Quota)
	}
	for _, model := range []string{"before", "reported", "new"} {
		if blocked, _, until := isAuthBlockedForModel(snapshot, model, now); !blocked || until.Before(now.Add(11*time.Hour)) {
			t.Fatalf("%s not cooled until %v", model, until)
		}
	}
	updateAggregatedAvailability(snapshot, now.Add(13*time.Hour))
	if blocked, _, _ := isAuthBlockedForModel(snapshot, "new", now.Add(13*time.Hour)); blocked {
		t.Fatal("expired gate still active")
	}
}

type testGateError struct{}

func (testGateError) Error() string { return "account balance exhausted" }

func (testGateError) StatusCode() int { return 402 }

func (testGateError) IsCredentialScoped() bool { return true }

func (testGateError) RetryAfter() *time.Duration { d := 12 * time.Hour; return &d }

type gateStreamExecutor struct {
	ProviderExecutor
	calls int
	mode  int
}

func (e *gateStreamExecutor) ExecuteStream(ctx context.Context, a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.calls++
	if e.mode == 0 {
		return nil, testGateError{}
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 2)
	if e.mode == 2 {
		chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("payload")}
	}
	chunks <- cliproxyexecutor.StreamChunk{Err: testGateError{}}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func TestCredentialGateStreamPool(t *testing.T) {
	for mode := 0; mode < 3; mode++ {
		ctx := context.Background()
		m := NewManager(nil, nil, nil)
		a := &Auth{ID: "gate-stream", Provider: "lobsterai"}
		if _, err := m.Register(ctx, a); err != nil {
			t.Fatal(err)
		}
		exec := &gateStreamExecutor{mode: mode}
		stream, err := m.executeStreamWithModelPool(ctx, exec, a, a.Provider, cliproxyexecutor.Request{}, cliproxyexecutor.Options{}, "alias", []string{"first", "second"}, true)
		if mode == 2 {
			if err != nil {
				t.Fatal(err)
			}
			for range stream.Chunks {
			}
		} else if err == nil {
			t.Fatal("missing stream error")
		}
		snap, _ := m.GetByID(a.ID)
		if exec.calls != 1 || snap.Quota.Reason != "payment_required" || time.Until(snap.Quota.NextRecoverAt) < 11*time.Hour {
			t.Fatalf("mode %d calls %d gate %+v", mode, exec.calls, snap.Quota)
		}
	}
}

func TestCredentialGatePreservesIndependentCooldown(t *testing.T) {
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	a := &Auth{ID: "independent", Provider: "test"}
	if _, err := m.Register(ctx, a); err != nil {
		t.Fatal(err)
	}
	modelDelay, gateDelay := 2*time.Hour, 30*time.Minute
	m.MarkResult(ctx, Result{AuthID: a.ID, Model: "limited", Error: &Error{HTTPStatus: 429}, RetryAfter: &modelDelay, ExecutionSeq: m.nextExecutionSeq()})
	snap, _ := m.GetByID(a.ID)
	if blocked, _, _ := isAuthBlockedForModel(snap, "fresh", time.Now()); blocked {
		t.Fatal("model quota blocked unrelated model")
	}
	m.MarkResult(ctx, Result{AuthID: a.ID, Model: "reporter", Error: &Error{HTTPStatus: 429}, RetryAfter: &gateDelay, CredentialScope: true, ExecutionSeq: m.nextExecutionSeq()})
	snap, _ = m.GetByID(a.ID)
	now := time.Now()
	if blocked, _, _ := isAuthBlockedForModel(snap, "fresh", now); !blocked {
		t.Fatal("missing credential gate")
	}
	now = now.Add(time.Hour)
	updateAggregatedAvailability(snap, now)
	if blocked, _, _ := isAuthBlockedForModel(snap, "fresh", now); blocked {
		t.Fatal("credential gate failed to expire")
	}
	if blocked, _, _ := isAuthBlockedForModel(snap, "limited", now); !blocked {
		t.Fatal("independent cooldown lost")
	}
}

func TestMergeActiveMetadataPreservesManagementState(t *testing.T) {
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	base := &Auth{ID: "merge", Provider: "qoder", Metadata: map[string]any{"name": "before"}}
	if _, err := m.Register(ctx, base); err != nil {
		t.Fatal(err)
	}
	updated := base.Clone()
	updated.Metadata["label"] = "prepared"
	disabled := base.Clone()
	disabled.Disabled = true
	disabled.Status = StatusDisabled
	if _, err := m.Update(ctx, disabled); err != nil {
		t.Fatal(err)
	}
	if got, err := m.MergeActiveMetadata(ctx, base, updated); err != nil || got != nil {
		t.Fatalf("replaced disabled credential: %v %v", got, err)
	}
	latest, _ := m.GetByID(base.ID)
	if !latest.Disabled {
		t.Fatal("disabled credential reactivated")
	}
	absent := &Auth{ID: "absent", Provider: "qoder"}
	if got, err := m.MergeActiveMetadata(ctx, absent, absent.Clone()); err != nil || got != nil {
		t.Fatalf("created missing record: %v %v", got, err)
	}
}
