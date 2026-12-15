package helps

import (
	"context"

	mrand "math/rand"

	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"

	log "github.com/sirupsen/logrus"
)

// QoderSleep waits for d or returns early when the context is cancelled.
func QoderSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// QoderQueueConfig captures the queue wait knobs for one request.
type QoderQueueConfig struct {
	mode      string
	MaxRounds int
	maxWait   time.Duration
	budget    time.Duration
	jitter    time.Duration
}

func QoderQueueConfigFrom(cfg *config.Config) QoderQueueConfig {
	qc := QoderQueueConfig{
		mode:      "visible",
		MaxRounds: 3,
		maxWait:   180 * time.Second,
		budget:    600 * time.Second,
		jitter:    2 * time.Second,
	}
	if cfg == nil {
		return qc
	}
	out := cfg.Qoder
	qc.mode = out.QueueWaitModeValue()
	qc.MaxRounds = out.QueueMaxRoundsValue()
	qc.maxWait = time.Duration(out.QueueMaxWaitSecondsValue()) * time.Second
	qc.budget = time.Duration(out.QueueBudgetSecondsValue()) * time.Second
	qc.jitter = time.Duration(out.QueueJitterSecondsValue()) * time.Second
	return qc
}

// qoderQueueWaitPlan decides whether and how long to wait for a queue signal.
// Visible/fast modes surface 503 + Retry-After immediately; only "wait" keeps
// the legacy silent wait loop.
func (qc QoderQueueConfig) WaitDuration(roundsUsed int, budgetUsed time.Duration, retryAfter time.Duration) (time.Duration, bool) {
	if qc.mode != "wait" {
		return 0, false
	}
	if roundsUsed >= qc.MaxRounds || retryAfter <= 0 || retryAfter > qc.maxWait {
		return 0, false
	}
	if budgetUsed > qc.budget || retryAfter > qc.budget-budgetUsed {
		return 0, false
	}
	jitter := time.Duration(0)
	if qc.jitter > 0 {
		jitter = time.Duration(mrand.Int63n(int64(qc.jitter) + 1))
	}
	if time.Second+jitter > min(qc.maxWait, qc.budget-budgetUsed)-retryAfter {
		return 0, false
	}
	return retryAfter + time.Second + jitter, true
}

// qoderQueueObservation keeps a bounded, process-local view of queue signals
// for the health endpoint (never stores prompts, tokens, or raw bodies).
type qoderQueueObservation struct {
	first time.Time
	last  time.Time
	count int
	kind  string
}

var (
	qoderQueueObsMu sync.Mutex
	qoderQueueObs   = map[string]*qoderQueueObservation{}
	qoderRiskStats  = map[string]int{}

	qoderRiskLastAt time.Time
)

func QoderNoteQueueObservation(scope string, queue QoderQueueSignal, success bool) {
	if scope == "" {
		return
	}
	now := time.Now()
	qoderQueueObsMu.Lock()
	defer qoderQueueObsMu.Unlock()
	if success {
		delete(qoderQueueObs, scope)
		return
	}
	entry := qoderQueueObs[scope]
	if entry == nil || now.Sub(entry.last) > 15*time.Minute {
		entry = &qoderQueueObservation{first: now}
		qoderQueueObs[scope] = entry
	}
	entry.last = now
	entry.count++
	entry.kind = queue.QueueType
	if len(qoderQueueObs) > 256 {
		// Drop the oldest entry to keep memory bounded.
		var oldestKey string
		var oldest time.Time
		for key, item := range qoderQueueObs {
			if oldestKey == "" || item.last.Before(oldest) {
				oldestKey, oldest = key, item.last
			}
		}
		if oldestKey != "" {
			delete(qoderQueueObs, oldestKey)
		}
	}
}

func QoderNoteRisk(kind string) {
	qoderQueueObsMu.Lock()
	qoderRiskStats[kind]++

	qoderRiskLastAt = time.Now()
	qoderQueueObsMu.Unlock()
}

// QoderHealthSnapshot exposes bounded queue/risk counters for /healthz.
func QoderHealthSnapshot() map[string]any {
	qoderQueueObsMu.Lock()
	defer qoderQueueObsMu.Unlock()
	now := time.Now()
	active := 0
	persistent := 0
	for _, item := range qoderQueueObs {
		if now.Sub(item.last) <= 15*time.Minute {
			active++
			if item.count >= 3 && item.last.Sub(item.first) >= 15*time.Minute {
				persistent++
			}
		}
	}
	risk := make(map[string]int, len(qoderRiskStats))
	for k, v := range qoderRiskStats {
		risk[k] = v
	}
	return map[string]any{
		"queue_active_scopes":     active,
		"queue_persistent_scopes": persistent,
		"risk":                    risk,

		"last_risk_at": qoderRiskLastAt.UTC().Format(time.RFC3339),
		"recovery":     QoderRecoverySnapshot(),
	}
}

// qoderLearnedMaxTokens stores learned per-model output token caps.
var (
	qoderMaxTokensMu    sync.Mutex
	qoderMaxTokensLimit = map[string]int{}
)

func QoderLearnMaxTokensLimit(modelKey, detail string) {
	limit, ok := LearnQoderMaxTokensLimit(detail)
	if !ok {
		return
	}
	key := strings.ToLower(strings.TrimSpace(modelKey))
	if key == "" {
		return
	}
	qoderMaxTokensMu.Lock()
	prev := qoderMaxTokensLimit[key]
	if prev != limit {
		qoderMaxTokensLimit[key] = limit
		logQoderLearnedLimit(key, limit)
	}
	qoderMaxTokensMu.Unlock()
}

func logQoderLearnedLimit(modelKey string, limit int) {
	log.Infof("qoder executor: learned max_tokens limit for %s = %d", modelKey, limit)
}

func QoderKnownMaxTokensLimit(modelKey string) int {
	key := strings.ToLower(strings.TrimSpace(modelKey))
	if key == "" {
		return 0
	}
	qoderMaxTokensMu.Lock()
	defer qoderMaxTokensMu.Unlock()
	return qoderMaxTokensLimit[key]
}

// qoderPacingGate limits per-credential concurrency and enforces a minimum gap.
type qoderPacingGate struct {
	mu        sync.Mutex
	inFlight  map[string]int
	lastAt    map[string]time.Time
	nextSweep time.Time
}

var sharedQoderPacing = &qoderPacingGate{
	inFlight: map[string]int{},
	lastAt:   map[string]time.Time{},
}

// acquire reserves a concurrency slot for authID. It returns a release func.
// A zero maxConcurrency bypasses the gate entirely.
func (g *qoderPacingGate) acquire(ctx context.Context, authID string, maxConcurrency int, minGap time.Duration) (func(), error) {
	if maxConcurrency <= 0 && minGap <= 0 {
		return func() {}, nil
	}
	if authID == "" {
		authID = "anonymous"
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g.mu.Lock()
		now := time.Now()
		if !now.Before(g.nextSweep) {
			for key, last := range g.lastAt {
				if g.inFlight[key] == 0 && now.Sub(last) >= minGap {
					delete(g.lastAt, key)
				}
			}
			g.nextSweep = now.Add(time.Minute)
		}
		if maxConcurrency <= 0 || g.inFlight[authID] < maxConcurrency {
			wait := time.Duration(0)
			if minGap > 0 {
				if last, ok := g.lastAt[authID]; ok {
					if d := minGap - time.Since(last); d > 0 {
						wait = d
					}
				}
			}
			if wait <= 0 {
				g.inFlight[authID]++
				g.lastAt[authID] = time.Now()
				g.mu.Unlock()
				released := false
				return func() {
					g.mu.Lock()
					if !released {
						released = true
						if g.inFlight[authID] > 0 {
							g.inFlight[authID]--
							if g.inFlight[authID] == 0 {
								delete(g.inFlight, authID)
								if time.Since(g.lastAt[authID]) >= minGap {
									delete(g.lastAt, authID)
								}
							}
						}
					}
					g.mu.Unlock()
				}, nil
			}
			g.mu.Unlock()
			if err := QoderSleep(ctx, wait); err != nil {
				return nil, err
			}
			continue
		}
		g.mu.Unlock()
		if err := QoderSleep(ctx, 50*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

func QoderAcquirePacing(ctx context.Context, cfg *config.Config, authID string) (func(), error) {
	if cfg == nil {
		return func() {}, nil
	}
	maxConcurrency := cfg.Qoder.PacingMaxConcurrencyValue()
	minGap := time.Duration(cfg.Qoder.PacingMinGapMsValue()) * time.Millisecond
	return sharedQoderPacing.acquire(ctx, authID, maxConcurrency, minGap)
}
