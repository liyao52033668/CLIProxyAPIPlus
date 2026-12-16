// Package management provides the management API handlers and middleware
// for configuring the server and managing auth files.
package management

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/access/guard"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codearts"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/joycode"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/buildinfo"
	codexsvc "github.com/router-for-me/CLIProxyAPI/v7/internal/codexinspection"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/service"
	internalwatcher "github.com/router-for-me/CLIProxyAPI/v7/internal/watcher"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v7/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type attemptInfo struct {
	count        int
	blockedUntil time.Time
	lastActivity time.Time // track last activity for cleanup
}

type CodexInspectionService interface {
	GetSnapshot() (codexsvc.LatestSnapshot, error)
	Run(ctx context.Context, req codexsvc.RunRequest) (codexsvc.LatestSnapshot, error)
	UpdateSettings(ctx context.Context, settings codexsvc.InspectionSettings) (codexsvc.LatestSnapshot, error)
	ExecuteActions(ctx context.Context, req codexsvc.ExecuteActionsRequest) (codexsvc.ExecuteActionsResult, error)
}

// attemptCleanupInterval controls how often stale IP entries are purged
const attemptCleanupInterval = 1 * time.Hour

// attemptMaxIdleTime controls how long an IP can be idle before cleanup
const attemptMaxIdleTime = 2 * time.Hour

// Handler aggregates config reference, persistence path and helpers.
type Handler struct {
	qoderDaily, lobsterDaily dailyCheckins

	cfg                      *config.Config
	configFilePath           string
	mu                       sync.Mutex
	codexUpdateMu            sync.Mutex
	attemptsMu               sync.Mutex
	failedAttempts           map[string]*attemptInfo // keyed by client IP
	authManager              *coreauth.Manager
	sdkAuthManager           *sdkAuth.Manager
	usageStats               *usage.RequestStatistics
	usageService             service.UsageProvider
	pricingService           service.PricingProvider
	tokenStore               coreauth.Store
	invalidAuthSnapshot      func() []internalwatcher.InvalidAuthEntry
	localPassword            string
	envSecret                string
	logDir                   string
	postAuthHook             coreauth.PostAuthHook
	codeArtsOAuthHandler     *codearts.OAuthWebHandler
	joyCodeOAuthHandler      *joycode.OAuthWebHandler
	codexInspectionService   CodexInspectionService
	apiCallResolver          apiCallResolver
	onOAuthModelAliasUpdated func()
	onOAuthSettingsUpdated   func()
	onCodexConfigUpdated     func() error
	authCache                managementAuthCache
}

// NewHandler creates a new management handler instance.
func NewHandler(cfg *config.Config, configFilePath string, manager *coreauth.Manager) *Handler {
	envSecret, _ := os.LookupEnv("MANAGEMENT_PASSWORD")
	envSecret = strings.TrimSpace(envSecret)

	h := &Handler{
		cfg:            cfg,
		configFilePath: configFilePath,
		failedAttempts: make(map[string]*attemptInfo),
		authManager:    manager,
		usageStats:     usage.GetRequestStatistics(),
		tokenStore:     sdkAuth.GetTokenStore(),
		// MANAGEMENT_PASSWORD is an authentication secret only; it must not
		// force-enable remote management access.
		envSecret: envSecret,
	}
	h.startAttemptCleanup()
	return h
}

// SetOnOAuthModelAliasUpdated sets the callback triggered after OAuthModelAlias updates.
func (h *Handler) SetOnOAuthModelAliasUpdated(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onOAuthModelAliasUpdated = fn
}

// SetOnOAuthSettingsUpdated sets the callback triggered after OAuthSettings updates.
func (h *Handler) SetOnOAuthSettingsUpdated(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onOAuthSettingsUpdated = fn
}

// SetOnCodexConfigUpdated sets the callback triggered after Codex API key updates.
func (h *Handler) SetOnCodexConfigUpdated(fn func() error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onCodexConfigUpdated = fn
}

func (h *Handler) updateCodexConfig(c *gin.Context, update func() (int, gin.H)) {
	h.codexUpdateMu.Lock()
	defer h.codexUpdateMu.Unlock()

	h.mu.Lock()
	previousCodexKeys := cloneCodexKeys(h.cfg.CodexKey)
	status, response := update()
	if status != 0 {
		h.mu.Unlock()
		c.JSON(status, response)
		return
	}
	if err := config.SaveConfigPreserveComments(h.configFilePath, h.cfg); err != nil {
		h.cfg.CodexKey = previousCodexKeys
		h.mu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save config: %v", err)})
		return
	}
	fn := h.onCodexConfigUpdated
	h.mu.Unlock()

	if err := invokeCodexConfigUpdated(fn); err != nil {
		h.mu.Lock()
		h.cfg.CodexKey = previousCodexKeys
		errRollbackSave := config.SaveConfigPreserveComments(h.configFilePath, h.cfg)
		h.mu.Unlock()
		errRollbackSync := invokeCodexConfigUpdated(fn)
		if errRollbackSave != nil || errRollbackSync != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to apply Codex config: %v; rollback save: %v; rollback sync: %v", err, errRollbackSave, errRollbackSync)})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to apply Codex config: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func invokeCodexConfigUpdated(fn func() error) (err error) {
	if fn == nil {
		return nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("callback panic: %v", recovered)
		}
	}()
	return fn()
}

func cloneCodexKeys(keys []config.CodexKey) []config.CodexKey {
	cloned := make([]config.CodexKey, len(keys))
	for i := range keys {
		cloned[i] = keys[i]
		cloned[i].Models = append([]config.CodexModel(nil), keys[i].Models...)
		if keys[i].Headers != nil {
			cloned[i].Headers = make(map[string]string, len(keys[i].Headers))
			for name, value := range keys[i].Headers {
				cloned[i].Headers[name] = value
			}
		}
		cloned[i].ExcludedModels = append([]string(nil), keys[i].ExcludedModels...)
	}
	return cloned
}

// startAttemptCleanup launches a background goroutine that periodically
// removes stale IP entries from failedAttempts to prevent memory leaks.
func (h *Handler) startAttemptCleanup() {
	go func() {
		ticker := time.NewTicker(attemptCleanupInterval)
		defer ticker.Stop()
		for range ticker.C {
			h.purgeStaleAttempts()
		}
	}()
}

// purgeStaleAttempts removes IP entries that have been idle beyond attemptMaxIdleTime
// and whose ban (if any) has expired.
func (h *Handler) purgeStaleAttempts() {
	now := time.Now()
	h.attemptsMu.Lock()
	defer h.attemptsMu.Unlock()
	for ip, ai := range h.failedAttempts {
		// Skip if still banned
		if !ai.blockedUntil.IsZero() && now.Before(ai.blockedUntil) {
			continue
		}
		// Remove if idle too long
		if now.Sub(ai.lastActivity) > attemptMaxIdleTime {
			delete(h.failedAttempts, ip)
		}
	}
}

// NewHandlerWithoutConfigFilePath creates a new management handler instance without a config file path.
func NewHandlerWithoutConfigFilePath(cfg *config.Config, manager *coreauth.Manager) *Handler {
	return NewHandler(cfg, "", manager)
}

// SetConfig updates the in-memory config reference when the server hot-reloads.
func (h *Handler) SetConfig(cfg *config.Config) {
	if h == nil {
		return
	}
	h.mu.Lock()
	prevSecretHash := ""
	if h.cfg != nil {
		prevSecretHash = h.cfg.RemoteManagement.SecretKey
	}
	h.cfg = cfg
	h.mu.Unlock()

	nextSecretHash := ""
	if cfg != nil {
		nextSecretHash = cfg.RemoteManagement.SecretKey
	}
	if prevSecretHash != nextSecretHash {
		// A rotated management secret must take effect immediately.
		h.authCache.invalidate()
	}
}

// configSnapshot reads h.cfg under h.mu, for code that runs outside the request holding it.
func (h *Handler) configSnapshot() *config.Config {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg
}

// SetAuthManager updates the auth manager reference used by management endpoints.
func (h *Handler) SetAuthManager(manager *coreauth.Manager) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.authManager != manager {
		h.authManager = manager
	}
}
func (h *Handler) authManagerSnapshot() *coreauth.Manager {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.authManager
}

// SetSDKAuthManager updates the SDK auth manager reference used for provider listing.
func (h *Handler) SetSDKAuthManager(manager *sdkAuth.Manager) { h.sdkAuthManager = manager }

// SetUsageStatistics allows replacing the usage statistics reference.
func (h *Handler) SetUsageStatistics(stats *usage.RequestStatistics) { h.usageStats = stats }

// SetUsageService sets the usage service for database operations.
func (h *Handler) SetUsageService(us service.UsageProvider) { h.usageService = us }

// SetPricingService sets the pricing service for database operations.
func (h *Handler) SetPricingService(ps service.PricingProvider) { h.pricingService = ps }

// SetInvalidAuthSnapshot registers a watcher-backed invalid auth snapshot provider.
func (h *Handler) SetInvalidAuthSnapshot(fn func() []internalwatcher.InvalidAuthEntry) {
	h.invalidAuthSnapshot = fn
}

// SetLocalPassword configures the runtime-local password accepted for localhost requests.
func (h *Handler) SetLocalPassword(password string) { h.localPassword = password }

// SetCodeArtsOAuthHandler sets the CodeArts OAuth web handler.
func (h *Handler) SetCodeArtsOAuthHandler(handler *codearts.OAuthWebHandler) {
	h.codeArtsOAuthHandler = handler
	if handler != nil {
		handler.SetAuthSuccessCallback(func(stateID string) {
			CompleteOAuthSession(stateID)
			CompleteOAuthSessionsByProvider("codearts")
		})
	}
}

// SetJoyCodeOAuthHandler sets the JoyCode OAuth web handler.
func (h *Handler) SetJoyCodeOAuthHandler(handler *joycode.OAuthWebHandler) {
	h.joyCodeOAuthHandler = handler
}

// SetLogDirectory updates the directory where main.log should be looked up.
func (h *Handler) SetLogDirectory(dir string) {
	if dir == "" {
		return
	}
	if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	h.logDir = dir
}

// SetPostAuthHook registers a hook to be called after auth record creation but before persistence.
func (h *Handler) SetPostAuthHook(hook coreauth.PostAuthHook) {
	h.postAuthHook = hook
}

func (h *Handler) SetCodexInspectionService(service CodexInspectionService) {
	h.codexInspectionService = service
}

// Middleware enforces access control for management endpoints.
// All requests (local and remote) require a valid management key.
// Additionally, remote access requires allow-remote-management=true.
func (h *Handler) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-CPA-VERSION", buildinfo.Version)
		c.Header("X-CPA-COMMIT", buildinfo.Commit)
		c.Header("X-CPA-BUILD-DATE", buildinfo.BuildDate)

		// Use the real TCP peer address rather than gin.ClientIP(), which can be
		// influenced by X-Forwarded-For / trusted-proxy settings and would let a
		// remote client spoof localhost to bypass allow-remote-management.
		clientIP, localClient := managementRequestClientIP(c.Request)

		if !localClient && guard.IsBlacklisted(clientIP) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "ip_blacklisted"})
			return
		}

		// Accept either Authorization: Bearer <key> or X-Management-Key
		var provided string
		if ah := c.GetHeader("Authorization"); ah != "" {
			parts := strings.SplitN(ah, " ", 2)
			if len(parts) == 2 && strings.ToLower(parts[0]) == "bearer" {
				provided = parts[1]
			} else {
				provided = ah
			}
		}
		if provided == "" {
			provided = c.GetHeader("X-Management-Key")
		}

		allowed, statusCode, errMsg := h.AuthenticateManagementKey(clientIP, localClient, provided)
		if !allowed {
			c.AbortWithStatusJSON(statusCode, gin.H{"error": errMsg})
			return
		}
		c.Next()
	}
}

// SecretExportMiddleware restricts plaintext credential reads to localhost unless
// remote secret export is explicitly enabled.
func (h *Handler) SecretExportMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		_, localClient := managementRequestClientIP(c.Request)
		if localClient {
			c.Next()
			return
		}

		allowSecretExport := false
		if h != nil {
			h.mu.Lock()
			if h.cfg != nil {
				allowSecretExport = h.cfg.RemoteManagement.AllowSecretExport
			}
			h.mu.Unlock()
		}
		if !allowSecretExport {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error":   "secret_export_disabled",
				"message": "remote secret export is disabled",
			})
			return
		}
		c.Next()
	}
}

// managementRequestClientIP extracts the peer IP from Request.RemoteAddr.
// RemoteAddr cannot be forged by client-controlled headers such as X-Forwarded-For.
func managementRequestClientIP(r *http.Request) (clientIP string, localClient bool) {
	if r == nil {
		return "", false
	}
	return guard.ParseClientIPAndLoopback(r.RemoteAddr)
}

// AuthenticateManagementKey verifies the provided management key for the given client.
// It mirrors the behaviour of Middleware() so non-HTTP callers can reuse the same logic.
func (h *Handler) AuthenticateManagementKey(clientIP string, localClient bool, provided string) (bool, int, string) {
	const maxFailures = 5
	const banDuration = 30 * time.Minute

	if h == nil {
		return false, http.StatusForbidden, "remote management disabled"
	}

	cfg := h.cfg
	var (
		allowRemote bool
		secretHash  string
	)
	if cfg != nil {
		allowRemote = cfg.RemoteManagement.AllowRemote
		secretHash = cfg.RemoteManagement.SecretKey
	}
	// Always respect cfg.RemoteManagement.AllowRemote for remote clients.
	// envSecret (MANAGEMENT_PASSWORD) is only used as an auth secret.
	envSecret := h.envSecret

	now := time.Now()
	h.attemptsMu.Lock()
	ai := h.failedAttempts[clientIP]
	if ai != nil && !ai.blockedUntil.IsZero() {
		if now.Before(ai.blockedUntil) {
			remaining := ai.blockedUntil.Sub(now).Round(time.Second)
			h.attemptsMu.Unlock()
			return false, http.StatusForbidden, fmt.Sprintf("IP banned due to too many failed attempts. Try again in %s", remaining)
		}
		// Ban expired, reset state
		ai.blockedUntil = time.Time{}
		ai.count = 0
	}
	h.attemptsMu.Unlock()

	if !localClient && !allowRemote {
		return false, http.StatusForbidden, "remote management disabled"
	}

	fail := func() {
		h.attemptsMu.Lock()
		aip := h.failedAttempts[clientIP]
		if aip == nil {
			aip = &attemptInfo{}
			h.failedAttempts[clientIP] = aip
		}
		aip.count++
		aip.lastActivity = time.Now()
		if aip.count >= maxFailures {
			aip.blockedUntil = time.Now().Add(banDuration)
			aip.count = 0
		}
		h.attemptsMu.Unlock()
	}

	reset := func() {
		h.attemptsMu.Lock()
		if ai := h.failedAttempts[clientIP]; ai != nil {
			ai.count = 0
			ai.blockedUntil = time.Time{}
		}
		h.attemptsMu.Unlock()
	}

	if secretHash == "" && envSecret == "" {
		return false, http.StatusForbidden, "remote management key not set"
	}

	if provided == "" {
		fail()
		return false, http.StatusUnauthorized, "missing management key"
	}

	if localClient {
		if lp := h.localPassword; lp != "" {
			if subtle.ConstantTimeCompare([]byte(provided), []byte(lp)) == 1 {
				reset()
				return true, 0, ""
			}
		}
	}

	if envSecret != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(envSecret)) == 1 {
		reset()
		return true, 0, ""
	}

	if secretHash == "" || !h.authCache.verify(secretHash, provided) {
		fail()
		return false, http.StatusUnauthorized, "invalid management key"
	}

	reset()

	return true, 0, ""
}

// persist saves the current in-memory config to disk.
func (h *Handler) persist(c *gin.Context) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.persistLocked(c)
}

// persistLocked saves the current in-memory config to disk.
// It expects the caller to hold h.mu.
func (h *Handler) persistLocked(c *gin.Context) bool {
	// Preserve comments when writing
	if err := config.SaveConfigPreserveComments(h.configFilePath, h.cfg); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save config: %v", err)})
		return false
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
	return true
}

// Helper methods for simple types
func (h *Handler) updateBoolField(c *gin.Context, set func(bool)) {
	var body struct {
		Value *bool `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Value == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	set(*body.Value)
	h.persist(c)
}

func (h *Handler) updateIntField(c *gin.Context, set func(int)) {
	var body struct {
		Value *int `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Value == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	set(*body.Value)
	h.persist(c)
}

func (h *Handler) updateStringField(c *gin.Context, set func(string)) {
	var body struct {
		Value *string `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Value == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	set(*body.Value)
	h.persist(c)
}
