package management

import (
	"context"
	"testing"
	"time"

	lobsterauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/lobsterai"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestAutoCheckinConfirmationAndRetry(t *testing.T) {
	for _, r := range []*lobsterauth.CheckinResult{nil, {}, {Claimed: true}, {NoActivityFound: true}, {ActionUnavailable: true}} {
		if lobsterConfirmed(r) {
			t.Fatalf("unconfirmed: %+v", r)
		}
	}
	for _, r := range []*lobsterauth.CheckinResult{{Claimed: true, Verified: true}, {AlreadyClaimed: true}, {ClaimedToday: true}} {
		if !lobsterConfirmed(r) {
			t.Fatalf("confirmed: %+v", r)
		}
	}
	claimable := map[string]any{"claim_status": "CLAIMABLE"}
	if qoderConfirmed(nil, nil) || qoderConfirmed([]map[string]any{claimable}, []map[string]any{{"ok": false}}) || qoderConfirmed([]map[string]any{claimable, claimable}, []map[string]any{{"ok": true}, {"ok": false}}) {
		t.Fatal("partial or empty claim recorded as success")
	}
	var w dailyCheckins
	now := time.Now()
	day := "today"
	if !w.begin("id", day, now, true) || w.begin("id", day, now, false) {
		t.Fatal("overlapping claims")
	}
	w.finish("id", day, now.Add(time.Minute), false)
	if w.begin("id", day, now.Add(dailyRetry), true) || !w.begin("id", day, now.Add(dailyRetry+time.Minute), false) {
		t.Fatal("unexpected retry window")
	}
	w.finish("id", day, now, true)
	if w.begin("id", day, now.Add(time.Hour), true) {
		t.Fatal("repeated manual claim")
	}
}

func TestAutoCheckinWorkerCancellationAndIsolation(t *testing.T) {
	enabled := true
	manager := coreauth.NewManager(&memoryAuthStore{}, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &Handler{authManager: manager, cfg: &config.Config{Qoder: config.QoderConfig{AutoCheckin: &enabled}}}
	for _, id := range []string{"first", "second"} {
		if _, err := manager.Register(ctx, &coreauth.Auth{ID: id, Provider: "qoder"}); err != nil {
			t.Fatal(err)
		}
	}
	seen := make(chan string, 2)
	attempt := func(ctx context.Context, a *coreauth.Auth) bool { seen <- a.ID; <-ctx.Done(); return false }
	w := &h.qoderDaily
	w.start(ctx, h, "qoder", attempt)
	w.start(ctx, h, "qoder", attempt)
	w.notify()
	for i := 0; i < 2; i++ {
		select {
		case <-seen:
		case <-time.After(3 * time.Second):
			t.Fatal("blocked account stalled worker")
		}
	}
	cancel()
	h.WaitCheckins(context.Background())
	if len(w.busy) != 0 {
		t.Fatal("inflight after cancellation")
	}
}

func TestAutoCheckinToggleRollbackAndResetDay(t *testing.T) {
	h := &Handler{cfg: &config.Config{}, configFilePath: t.TempDir()}
	for _, provider := range []string{"qoder", lobsterAIProvider} {
		if err := h.saveCheckinToggle(provider, true); err == nil {
			t.Fatal("save to directory unexpectedly succeeded")
		}
		if on, _ := h.dailySettings(provider); on {
			t.Fatal("failed write kept enabled toggle")
		}
	}
	now := time.Date(2026, 12, 16, 23, 59, 0, 0, time.FixedZone("offset", -3600))
	if checkinDay(now, "UTC") != "2026-12-17" || checkinDay(now, "") != "2026-12-16" {
		t.Fatal("check-in date ignored timezone")
	}
}
