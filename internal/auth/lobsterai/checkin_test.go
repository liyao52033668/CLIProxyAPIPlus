package lobsterai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestErrorStatusCodeMapsSessionExpiry(t *testing.T) {
	cases := []struct {
		name string
		err  *Error
		want int
	}{
		{name: "http 401", err: &Error{Status: http.StatusUnauthorized}, want: http.StatusUnauthorized},
		{name: "http 403", err: &Error{Status: http.StatusForbidden}, want: http.StatusUnauthorized},
		{name: "envelope 40100", err: &Error{Status: http.StatusOK, Code: 40100}, want: http.StatusUnauthorized},
		{name: "envelope 40101", err: &Error{Status: http.StatusOK, Code: 40101}, want: http.StatusUnauthorized},
		{name: "envelope -1", err: &Error{Status: http.StatusOK, Code: -1}, want: http.StatusUnauthorized},
		{name: "payment required", err: &Error{Status: http.StatusPaymentRequired, Code: 40201}, want: http.StatusPaymentRequired},
		{name: "unknown business code on 200", err: &Error{Status: http.StatusOK, Code: 50000}, want: 0},
		{name: "nil", err: nil, want: 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := testCase.err.StatusCode(); got != testCase.want {
				t.Fatalf("StatusCode() = %d, want %d", got, testCase.want)
			}
		})
	}
}

func TestDailyCheckinRunsSlotContextCheckinVerify(t *testing.T) {
	allowLoopbackForTest(t)
	resetClientVersionCache()
	t.Cleanup(resetClientVersionCache)

	originalUpdateURL := clientVersionUpdateURL
	t.Cleanup(func() { clientVersionUpdateURL = originalUpdateURL })

	var claimed atomic.Bool
	var actionCalls atomic.Int32
	var slotCalls atomic.Int32
	actionBody := make(chan map[string]any, 1)
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/update":
			probes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"value": map[string]any{"version": "2026.12.99"}},
			})
		case r.URL.Path == "/api/client-activities/slot":
			slotCalls.Add(1)
			if got := r.URL.Query().Get("placement"); got != "desktop_sidebar" {
				t.Errorf("placement = %q, want desktop_sidebar", got)
			}
			if got := r.URL.Query().Get("clientVersion"); got != "2026.12.99" {
				t.Errorf("clientVersion = %q, want the probed version", got)
			}
			if got := r.URL.Query().Get("containerApiVersion"); got != "2" {
				t.Errorf("containerApiVersion = %q, want 2", got)
			}
			if got := r.URL.Query().Get("platform"); got != "win32" {
				t.Errorf("platform = %q, want win32", got)
			}
			if got := r.Header.Get("User-Agent"); got != "LobsterAI/2026.12.99" {
				t.Errorf("User-Agent = %q, want the probed client version", got)
			}
			writeEnvelope(t, w, map[string]any{
				"slotState": "available",
				"activity":  map[string]any{"activityCode": "daily-1", "configRevision": 3},
			})
		case r.URL.Path == "/api/client-activities/daily-1/context":
			if got := r.URL.Query().Get("configRevision"); got != "3" {
				t.Errorf("configRevision = %q, want 3", got)
			}
			writeEnvelope(t, w, map[string]any{
				"state":   map[string]any{"claimedToday": claimed.Load()},
				"actions": []string{"check_in"},
			})
		case r.URL.Path == "/api/client-activities/daily-1/actions/check_in":
			actionCalls.Add(1)
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			var body map[string]any
			if errDecode := json.NewDecoder(r.Body).Decode(&body); errDecode != nil {
				t.Errorf("decode action body: %v", errDecode)
			}
			actionBody <- body
			claimed.Store(true)
			writeEnvelope(t, w, map[string]any{"result": map[string]any{"rewardCredits": 100}})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	clientVersionUpdateURL = server.URL + "/update"

	service := NewService(server.Client())
	if errSet := service.SetServerBaseURL(server.URL); errSet != nil {
		t.Fatalf("SetServerBaseURL: %v", errSet)
	}
	result, errCheckin := service.DailyCheckin(context.Background(), fixtureToken("fixture", "access"))
	if errCheckin != nil {
		t.Fatalf("DailyCheckin: %v", errCheckin)
	}
	if !result.Claimed || !result.Verified || !result.ClaimedToday {
		t.Fatalf("result = %#v, want a verified claim", result)
	}
	if result.ActivityCode != "daily-1" || result.RewardCredits != 100 {
		t.Fatalf("result = %#v, want activity daily-1 with 100 credits", result)
	}
	if actionCalls.Load() != 1 || slotCalls.Load() != 1 {
		t.Fatalf("action calls = %d, slot calls = %d, want 1/1", actionCalls.Load(), slotCalls.Load())
	}
	sawActionBody := <-actionBody
	if probes.Load() != 1 {
		t.Fatalf("version probes: %d", probes.Load())
	}
	if sawActionBody["configRevision"] != float64(3) {
		t.Fatalf("configRevision = %#v, want 3", sawActionBody["configRevision"])
	}
	idempotencyKey, _ := sawActionBody["idempotencyKey"].(string)
	if len(idempotencyKey) != 36 || strings.Count(idempotencyKey, "-") != 4 {
		t.Fatalf("idempotencyKey = %q, want a uuid", idempotencyKey)
	}
	if _, ok := sawActionBody["payload"].(map[string]any); !ok {
		t.Fatalf("payload = %#v, want an object", sawActionBody["payload"])
	}
}

func TestDailyCheckinSkipsAlreadyClaimedActivity(t *testing.T) {
	allowLoopbackForTest(t)
	resetClientVersionCache()
	t.Cleanup(resetClientVersionCache)

	originalUpdateURL := clientVersionUpdateURL
	t.Cleanup(func() { clientVersionUpdateURL = originalUpdateURL })

	var actionCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/update":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"value": map[string]any{"version": "2026.12.11"}}})
		case "/api/client-activities/slot":
			writeEnvelope(t, w, map[string]any{
				"slotState": "available",
				"activity":  map[string]any{"activityCode": "daily-1", "configRevision": 1},
			})
		case "/api/client-activities/daily-1/context":
			writeEnvelope(t, w, map[string]any{
				"state":   map[string]any{"claimedToday": true},
				"actions": []string{"check_in"},
			})
		case "/api/client-activities/daily-1/actions/check_in":
			actionCalls.Add(1)
			writeEnvelope(t, w, map[string]any{"result": map[string]any{}})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()
	clientVersionUpdateURL = server.URL + "/update"

	service := NewService(server.Client())
	if errSet := service.SetServerBaseURL(server.URL); errSet != nil {
		t.Fatalf("SetServerBaseURL: %v", errSet)
	}
	result, errCheckin := service.DailyCheckin(context.Background(), fixtureToken("fixture", "access"))
	if errCheckin != nil {
		t.Fatalf("DailyCheckin: %v", errCheckin)
	}
	if result.Claimed || !result.AlreadyClaimed || !result.ClaimedToday {
		t.Fatalf("result = %#v, want already-claimed state", result)
	}
	if actionCalls.Load() != 0 {
		t.Fatalf("check_in called %d times for an already-claimed activity", actionCalls.Load())
	}
}

func TestDailyCheckinReportsNoActivity(t *testing.T) {
	allowLoopbackForTest(t)
	resetClientVersionCache()
	t.Cleanup(resetClientVersionCache)

	originalUpdateURL := clientVersionUpdateURL
	t.Cleanup(func() { clientVersionUpdateURL = originalUpdateURL })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/update":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"value": map[string]any{"version": "2026.12.11"}}})
		case "/api/client-activities/slot":
			writeEnvelope(t, w, map[string]any{"slotState": "empty"})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()
	clientVersionUpdateURL = server.URL + "/update"

	service := NewService(server.Client())
	if errSet := service.SetServerBaseURL(server.URL); errSet != nil {
		t.Fatalf("SetServerBaseURL: %v", errSet)
	}
	result, errCheckin := service.DailyCheckin(context.Background(), fixtureToken("fixture", "access"))
	if errCheckin != nil {
		t.Fatalf("DailyCheckin: %v", errCheckin)
	}
	if !result.NoActivityFound || result.Claimed {
		t.Fatalf("result = %#v, want no-activity state", result)
	}
}

func TestFetchUsageKeepsSummaryWhenQuotaEndpointFails(t *testing.T) {
	allowLoopbackForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/profile-summary":
			writeEnvelope(t, w, map[string]any{"totalCreditsRemaining": 5297.72})
		case "/api/user/quota":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":50000,"message":"boom"}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	service := NewService(server.Client())
	if errSet := service.SetServerBaseURL(server.URL); errSet != nil {
		t.Fatalf("SetServerBaseURL: %v", errSet)
	}
	usage, errUsage := service.FetchUsage(context.Background(), fixtureToken("fixture", "access"))
	if errUsage != nil {
		t.Fatalf("FetchUsage: %v", errUsage)
	}
	if usage == nil || usage.CreditsRemaining != 5297.72 {
		t.Fatalf("usage = %#v, want the profile-summary ledger balance", usage)
	}
}

func TestFetchClientVersionCoalescesAndPreservesLastKnown(t *testing.T) {
	resetClientVersionCache()
	original := clientVersionUpdateURL
	defer func() { clientVersionUpdateURL = original; resetClientVersionCache() }()
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) > 1 {
			w.WriteHeader(503)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"value": map[string]any{"version": "2026.12.98"}}})
	}))
	defer server.Close()
	clientVersionUpdateURL = server.URL
	s := NewService(server.Client())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.FetchClientVersion(ctx)
	results := make(chan string, 8)
	for i := 0; i < 8; i++ {
		go func() { results <- s.FetchClientVersion(context.Background()) }()
	}
	for i := 0; i < 8; i++ {
		if v := <-results; v != "2026.12.98" {
			t.Fatal(v)
		}
	}
	if count.Load() != 1 {
		t.Fatalf("probes %d", count.Load())
	}
	clientVersionCache.Lock()
	clientVersionCache.expiresAt = time.Time{}
	clientVersionCache.Unlock()
	if got := s.FetchClientVersion(context.Background()); got != "2026.12.98" {
		t.Fatal(got)
	}
}
