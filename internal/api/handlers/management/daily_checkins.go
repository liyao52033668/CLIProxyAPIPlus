package management

import (
	"context"
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"net/http"
	"strings"
	"sync"
	"time"
)

const dailyRetry = 30 * time.Minute

type dailyRun struct {
	date       string
	succeeded  bool
	retryAfter time.Time
}
type dailyCheckins struct {
	mu      sync.Mutex
	running bool
	done    chan struct{}
	wake    chan struct{}
	runs    map[string]dailyRun
	busy    map[string]bool
}
type dailyAttempt func(context.Context, *coreauth.Auth) bool

// The day is local unless the operator specifies the provider's reset location.
func checkinDay(now time.Time, zone string) string {
	if zone != "" {
		if loc, err := time.LoadLocation(zone); err == nil {
			now = now.In(loc)
		}
	}
	return now.Format("2006-01-02")
}

func (h *Handler) dailySettings(provider string) (bool, string) {
	if h == nil {
		return false, ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil {
		return false, ""
	}
	if provider == lobsterAIProvider {
		return h.cfg.LobsterAI.AutoCheckinEnabled(), h.cfg.LobsterAI.CheckinTimezone
	}
	return h.cfg.Qoder.AutoCheckinEnabled(), h.cfg.Qoder.CheckinTimezone
}

func (w *dailyCheckins) begin(id, day string, now time.Time, auto bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy[id] {
		return false
	}
	if r := w.runs[id]; auto && r.date == day && (r.succeeded || now.Before(r.retryAfter)) {
		return false
	}
	if w.busy == nil {
		w.busy = make(map[string]bool)
	}
	w.busy[id] = true
	return true
}

func (w *dailyCheckins) finish(id, day string, end time.Time, success bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.busy, id)
	if w.runs == nil {
		w.runs = make(map[string]dailyRun)
	}
	r := dailyRun{date: day, succeeded: success}
	if !success {
		if old := w.runs[id]; old.date == day && old.succeeded {
			return
		}
		r.retryAfter = end.Add(dailyRetry)
	}
	w.runs[id] = r
}

func (w *dailyCheckins) notify() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *dailyCheckins) start(ctx context.Context, h *Handler, provider string, attempt dailyAttempt) {
	if h == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		return
	}
	w.running = true
	w.done = make(chan struct{})
	w.wake = make(chan struct{}, 1)
	wake := w.wake
	w.mu.Unlock()
	go func() {
		var workers sync.WaitGroup
		defer func() {
			workers.Wait()
			w.mu.Lock()
			w.running = false
			close(w.done)
			w.mu.Unlock()
		}()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		slots := make(chan struct{}, 4)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-wake:
			}
			w.sweep(ctx, h, provider, time.Now(), attempt, func(run func()) bool {
				select {
				case slots <- struct{}{}:
					workers.Add(1)
					go func() {
						defer workers.Done()
						defer func() { <-slots; w.notify() }()
						run()
					}()
					return true
				default:
					return false
				}
			})
		}
	}()
}

func (h *Handler) WaitCheckins(ctx context.Context) {
	if h == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, w := range []*dailyCheckins{&h.qoderDaily, &h.lobsterDaily} {
		w.mu.Lock()
		done := w.done
		w.mu.Unlock()
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (w *dailyCheckins) sweep(ctx context.Context, h *Handler, provider string, now time.Time, attempt dailyAttempt, dispatch func(func()) bool) {
	enabled, zone := h.dailySettings(provider)
	if !enabled || ctx.Err() != nil {
		return
	}
	manager := h.authManagerSnapshot()
	if manager == nil {
		return
	}
	start := time.Now()
	day := checkinDay(now, zone)
	active := map[string]bool{}
	for _, item := range manager.List() {
		if item != nil && item.ID != "" && !item.Disabled && item.Status != coreauth.StatusDisabled && strings.EqualFold(strings.TrimSpace(item.Provider), provider) {
			active[item.ID] = true
		}
	}
	w.mu.Lock()
	for id := range w.runs {
		if !active[id] && !w.busy[id] {
			delete(w.runs, id)
		}
	}
	w.mu.Unlock()
	for id := range active {
		if ctx.Err() != nil {
			return
		}
		if !w.begin(id, day, now, true) {
			continue
		}
		run := func() {
			success := false
			defer func() {
				if recover() != nil {
					log.Warnf("%s check-in failed unexpectedly", provider)
				}
				w.finish(id, day, now.Add(time.Since(start)), success)
			}()
			if on, _ := h.dailySettings(provider); !on || ctx.Err() != nil || h.authManagerSnapshot() != manager {
				return
			}
			current, ok := manager.GetByID(id)
			if !ok || current == nil || current.Disabled || current.Status == coreauth.StatusDisabled || !strings.EqualFold(strings.TrimSpace(current.Provider), provider) {
				return
			}
			success = attempt(ctx, current)
		}
		if dispatch == nil {
			run()
		} else if !dispatch(run) {
			w.mu.Lock()
			delete(w.busy, id)
			w.mu.Unlock()
			return
		}
	}
}

func checkinIndex(c *gin.Context) string {
	if index := strings.TrimSpace(c.Query("auth_index")); index != "" {
		return index
	}
	return strings.TrimSpace(c.Query("authIndex"))
}

func (h *Handler) saveCheckinToggle(provider string, value bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil {
		return errors.New("config not available")
	}
	field := &h.cfg.Qoder.AutoCheckin
	if provider == lobsterAIProvider {
		field = &h.cfg.LobsterAI.AutoCheckin
	}
	old := *field
	*field = &value
	if err := config.SaveConfigPreserveComments(h.configFilePath, h.cfg); err != nil {
		*field = old
		return err
	}
	return nil
}

func (h *Handler) putCheckinToggle(c *gin.Context, provider string) {
	var body struct {
		Value *bool `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Value == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if h == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "config not available"})
		return
	}
	if err := h.saveCheckinToggle(provider, *body.Value); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save config: " + err.Error()})
		return
	}
	if *body.Value {
		if provider == lobsterAIProvider {
			h.lobsterDaily.notify()
		} else {
			h.qoderDaily.notify()
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", provider + "-auto-checkin": *body.Value})
}
