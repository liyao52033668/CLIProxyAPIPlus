// Package cliproxy provides the core service implementation for the CLI Proxy API.
// It includes service lifecycle management, authentication handling, file watching,
// and integration with various AI service providers through a unified interface.
package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/api"
	kiroauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/kiro"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	clauderesponses "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/claude/openai/responses"
	keeperapp "github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/app"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/service"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/diff"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/synthesizer"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/wsrelay"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v7/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	log "github.com/sirupsen/logrus"
)

const qoderModelRefreshCheckInterval = 15 * time.Minute

// Service wraps the proxy server lifecycle so external programs can embed the CLI proxy.
// It manages the complete lifecycle including authentication, file watching, HTTP server,
// and integration with various AI service providers.
type Service struct {
	// cfg holds the current application configuration.
	cfg *config.Config

	// cfgMu protects concurrent access to the configuration.
	cfgMu sync.RWMutex

	// configUpdateMu serializes config updates across watcher + home.
	configUpdateMu sync.Mutex

	// configSyncMu serializes management-triggered config reconciliation.
	configSyncMu sync.Mutex

	// configPath is the path to the configuration file.
	configPath string

	// tokenProvider handles loading token-based clients.
	tokenProvider TokenClientProvider

	// apiKeyProvider handles loading API key-based clients.
	apiKeyProvider APIKeyClientProvider

	// watcherFactory creates file watcher instances.
	watcherFactory WatcherFactory

	// hooks provides lifecycle callbacks.
	hooks Hooks

	// serverOptions contains additional server configuration options.
	serverOptions []api.ServerOption

	// earlyListener is a pre-bound TCP listener created before heavy initialization.
	// It is passed to the server to avoid PaaS startup timeouts.
	earlyListener net.Listener

	// server is the HTTP API server instance.
	server *api.Server

	// pprofServer manages the optional pprof HTTP debug server.
	pprofServer *pprofServer

	// serverErr channel for server startup/shutdown errors.
	serverErr chan error

	// watcher handles file system monitoring.
	watcher *WatcherWrapper

	// watcherCancel cancels the watcher context.
	watcherCancel context.CancelFunc

	// authUpdates channel for authentication updates.
	authUpdates chan watcher.AuthUpdate

	// authQueueStop cancels the auth update queue processing.
	authQueueStop context.CancelFunc

	// authManager handles legacy authentication operations.
	authManager *sdkAuth.Manager

	// accessManager handles request authentication providers.
	accessManager *sdkaccess.Manager

	// coreManager handles core authentication and execution.
	coreManager *coreauth.Manager

	// shutdownOnce ensures shutdown is called only once.
	shutdownOnce sync.Once

	// wsGateway manages websocket Gemini providers.
	wsGateway *wsrelay.Manager

	homeClient *home.Client
	homeCancel context.CancelFunc

	// authUpdateMu serializes revision tracking for auth updates.
	authUpdateMu sync.Mutex
	// authRevisions tracks the last applied watcher revision per auth ID so
	// out-of-order (stale) updates can be dropped instead of overwriting
	// newer runtime state.
	authRevisions map[string]uint64
}

// RegisterUsagePlugin registers a usage plugin on the global usage manager.
// This allows external code to monitor API usage and token consumption.
//
// Parameters:
//   - plugin: The usage plugin to register
func (s *Service) RegisterUsagePlugin(plugin usage.Plugin) {
	usage.RegisterPlugin(plugin)
}

// SetUsageService sets the usage service for the management handler.
func (s *Service) SetUsageService(usageService service.UsageProvider) {
	if s.server != nil {
		s.server.SetUsageService(usageService)
	}
}

// SetPricingService sets the pricing service for the management handler.
func (s *Service) SetPricingService(pricingService service.PricingProvider) {
	if s.server != nil {
		s.server.SetPricingService(pricingService)
	}
}

// GetWatcher returns the underlying WatcherWrapper instance.
// This allows external components (e.g., RefreshManager) to interact with the watcher.
// Returns nil if the service or watcher is not initialized.
func (s *Service) GetWatcher() *WatcherWrapper {
	if s == nil {
		return nil
	}
	return s.watcher
}

// newDefaultAuthManager creates a default authentication manager with all supported providers.
func newDefaultAuthManager() *sdkAuth.Manager {
	return sdkAuth.NewManager(
		sdkAuth.GetTokenStore(),
		sdkAuth.NewGeminiAuthenticator(),
		sdkAuth.NewCodexAuthenticator(),
		sdkAuth.NewClaudeAuthenticator(),
		sdkAuth.NewAntigravityAuthenticator(),
		sdkAuth.NewKimiAuthenticator(),
		sdkAuth.NewKimiAIAuthenticator(),
		sdkAuth.NewKimiAIDotAuthenticator(),
		sdkAuth.NewGitLabAuthenticator(),
		sdkAuth.NewXAIAuthenticator(),
	)
}

func (s *Service) ensureAuthUpdateQueue(ctx context.Context) {
	if s == nil {
		return
	}
	if s.authUpdates == nil {
		s.authUpdates = make(chan watcher.AuthUpdate, 256)
	}
	if s.authQueueStop != nil {
		return
	}
	queueCtx, cancel := context.WithCancel(ctx)
	s.authQueueStop = cancel
	go s.consumeAuthUpdates(queueCtx)
}

func (s *Service) consumeAuthUpdates(ctx context.Context) {
	ctx = coreauth.WithSkipPersist(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case update, ok := <-s.authUpdates:
			if !ok {
				return
			}
			s.handleAuthUpdate(ctx, update)
		labelDrain:
			for {
				select {
				case nextUpdate := <-s.authUpdates:
					s.handleAuthUpdate(ctx, nextUpdate)
				default:
					break labelDrain
				}
			}
		}
	}
}

func (s *Service) emitAuthUpdate(ctx context.Context, update watcher.AuthUpdate) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.watcher != nil && s.watcher.DispatchRuntimeAuthUpdate(update) {
		return
	}
	if s.authUpdates != nil {
		select {
		case s.authUpdates <- update:
			return
		default:
			log.Debugf("auth update queue saturated, applying inline action=%v id=%s", update.Action, update.ID)
		}
	}
	s.handleAuthUpdate(ctx, update)
}

func (s *Service) handleAuthUpdate(ctx context.Context, update watcher.AuthUpdate) {
	if update.Applied != nil {
		defer close(update.Applied)
	}
	if s == nil {
		return
	}
	if !s.trackAuthUpdateRevision(&update) {
		return
	}
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	if cfg == nil || s.coreManager == nil {
		return
	}
	switch update.Action {
	case watcher.AuthUpdateActionAdd, watcher.AuthUpdateActionModify:
		if update.Auth == nil || update.Auth.ID == "" {
			return
		}
		s.applyCoreAuthAddOrUpdate(ctx, update.Auth)
	case watcher.AuthUpdateActionDelete:
		id := update.ID
		if id == "" && update.Auth != nil {
			id = update.Auth.ID
		}
		if id == "" {
			return
		}
		s.applyCoreAuthRemoval(ctx, id)
	default:
		log.Debugf("received unknown auth update action: %v", update.Action)
	}
}

// trackAuthUpdateRevision records the watcher revision of an auth update and reports
// whether it should be applied. Updates carrying a revision older than the last
// applied revision for the same auth ID are stale out-of-order events and are dropped.
// Unversioned updates (revision 0) are always applied.
func (s *Service) trackAuthUpdateRevision(update *watcher.AuthUpdate) bool {
	if s == nil || update == nil {
		return true
	}
	id := update.ID
	if id == "" && update.Auth != nil {
		id = update.Auth.ID
	}
	if id == "" {
		return true
	}
	rev := update.Revision()
	if rev == 0 {
		return true
	}
	s.authUpdateMu.Lock()
	defer s.authUpdateMu.Unlock()
	if s.authRevisions == nil {
		s.authRevisions = make(map[string]uint64)
	}
	if prevRev, exists := s.authRevisions[id]; exists && rev <= prevRev {
		log.Debugf("skipping stale auth update for %s: rev %d <= processed %d", id, rev, prevRev)
		return false
	}
	s.authRevisions[id] = rev
	return true
}

func (s *Service) ensureWebsocketGateway() {
	if s == nil {
		return
	}
	if s.wsGateway != nil {
		return
	}
	opts := wsrelay.Options{
		Path:           "/v1/ws",
		OnConnected:    s.wsOnConnected,
		OnDisconnected: s.wsOnDisconnected,
		LogDebugf:      log.Debugf,
		LogInfof:       log.Infof,
		LogWarnf:       log.Warnf,
	}
	if s.cfg != nil && s.cfg.Timeouts.WSRelayReadSeconds > 0 {
		opts.ReadTimeout = time.Duration(s.cfg.Timeouts.WSRelayReadSeconds) * time.Second
	}
	if s.cfg != nil && s.cfg.Timeouts.WSRelayWriteSeconds > 0 {
		opts.WriteTimeout = time.Duration(s.cfg.Timeouts.WSRelayWriteSeconds) * time.Second
	}
	if s.cfg != nil && s.cfg.Timeouts.WSRelayHeartbeatSeconds > 0 {
		opts.HeartbeatInterval = time.Duration(s.cfg.Timeouts.WSRelayHeartbeatSeconds) * time.Second
	}
	s.wsGateway = wsrelay.NewManager(opts)
}

func (s *Service) wsOnConnected(channelID string) {
	if s == nil || channelID == "" {
		return
	}
	if !strings.HasPrefix(strings.ToLower(channelID), "aistudio-") {
		return
	}
	if s.coreManager != nil {
		if existing, ok := s.coreManager.GetByID(channelID); ok && existing != nil {
			if !existing.Disabled && existing.Status == coreauth.StatusActive {
				return
			}
		}
	}
	now := time.Now().UTC()
	auth := &coreauth.Auth{
		ID:         channelID,  // keep channel identifier as ID
		Provider:   "aistudio", // logical provider for switch routing
		Label:      channelID,  // display original channel id
		Status:     coreauth.StatusActive,
		CreatedAt:  now,
		UpdatedAt:  now,
		Attributes: map[string]string{"runtime_only": "true"},
		Metadata:   map[string]any{"email": channelID}, // metadata drives logging and usage tracking
	}
	log.Infof("websocket provider connected: %s", channelID)
	s.emitAuthUpdate(context.Background(), watcher.AuthUpdate{
		Action: watcher.AuthUpdateActionAdd,
		ID:     auth.ID,
		Auth:   auth,
	})
}

func (s *Service) wsOnDisconnected(channelID string, reason error) {
	if s == nil || channelID == "" {
		return
	}
	if reason != nil {
		if strings.Contains(reason.Error(), "replaced by new connection") {
			log.Infof("websocket provider replaced: %s", channelID)
			return
		}
		log.Warnf("websocket provider disconnected: %s (%v)", channelID, reason)
	} else {
		log.Infof("websocket provider disconnected: %s", channelID)
	}
	ctx := context.Background()
	s.emitAuthUpdate(ctx, watcher.AuthUpdate{
		Action: watcher.AuthUpdateActionDelete,
		ID:     channelID,
	})
}

func (s *Service) applyCoreAuthAddOrUpdate(ctx context.Context, auth *coreauth.Auth) {
	if s == nil || s.coreManager == nil || auth == nil || auth.ID == "" {
		return
	}
	auth = auth.Clone()
	s.ensureExecutorsForAuth(auth)

	// IMPORTANT: Update coreManager FIRST, before model registration.
	// This ensures that configuration changes (proxy_url, prefix, etc.) take effect
	// immediately for API calls, rather than waiting for model registration to complete.
	op := "register"
	var err error
	if existing, ok := s.coreManager.GetByID(auth.ID); ok {
		auth.CreatedAt = existing.CreatedAt
		// A file snapshot's runtime state is preserved by the manager's own
		// file-snapshot merge; pre-copying refresh state here would defeat the
		// generation-based staleness check that discards stale snapshots.
		if !auth.HasFileSnapshot() && !existing.Disabled && existing.Status != coreauth.StatusDisabled && !auth.Disabled && auth.Status != coreauth.StatusDisabled {
			auth.LastRefreshedAt = existing.LastRefreshedAt
			auth.NextRefreshAfter = existing.NextRefreshAfter
			if len(auth.ModelStates) == 0 && len(existing.ModelStates) > 0 {
				auth.ModelStates = existing.ModelStates
			}
		}
		op = "update"
		updated, errUpdate := s.coreManager.Update(ctx, auth)
		err = errUpdate
		if errUpdate == nil && updated != nil {
			if auth.HasFileSnapshot() || updated.Generation == existing.Generation {
				log.Debugf("skipping stale auth update for %s: incoming snapshot did not advance generation (gen=%d)", auth.ID, existing.Generation)
				if auth.HasFileSnapshot() {
					if w := s.watcher; w != nil {
						w.RereadDiscardedFileSnapshot(auth)
					}
				}
				auth = updated
			} else {
				auth = updated
			}
		}
	} else {
		registered, errRegister := s.coreManager.Register(ctx, auth)
		err = errRegister
		if errRegister == nil && registered != nil {
			auth = registered
		}
	}
	if err != nil {
		log.Errorf("failed to %s auth %s: %v", op, auth.ID, err)
		current, ok := s.coreManager.GetByID(auth.ID)
		if !ok || current.Disabled {
			s.clearQoderContractsForAuth(auth)
			GlobalModelRegistry().UnregisterClient(auth.ID)
			return
		}
		auth = current
	}

	// Register models after auth is updated in coreManager.
	// This operation may block on network calls, but the auth configuration
	// is already effective at this point.
	s.registerModelsForAuth(auth)
	s.coreManager.ReconcileRegistryModelStates(ctx, auth.ID)

	// Refresh the scheduler entry so that the auth's supportedModelSet is rebuilt
	// from the now-populated global model registry. Without this, newly added auths
	// have an empty supportedModelSet (because Register/Update upserts into the
	// scheduler before registerModelsForAuth runs) and are invisible to the scheduler.
	s.coreManager.RefreshSchedulerEntry(auth.ID)
}

func (s *Service) applyCoreAuthRemoval(ctx context.Context, id string) {
	if s == nil || id == "" {
		return
	}
	if s.coreManager == nil {
		return
	}
	executor.ClearQoderRuntimeState(id)
	GlobalModelRegistry().UnregisterClient(id)
	if existing, ok := s.coreManager.GetByID(id); ok && existing != nil {
		existing.Disabled = true
		existing.Status = coreauth.StatusDisabled
		if _, err := s.coreManager.Update(ctx, existing); err != nil {
			log.Errorf("failed to disable auth %s: %v", id, err)
		}
		providerName := strings.ToLower(strings.TrimSpace(existing.Provider))
		if providerName == "codex" {
			executor.CloseCodexWebsocketSessionsForAuthID(existing.ID, "auth_removed")
			s.ensureExecutorsForAuth(existing)
		}
		if providerName == "xai" {
			executor.CloseXAIWebsocketSessionsForAuthID(existing.ID, "auth_removed")
			s.ensureExecutorsForAuth(existing)
		}
	}
}

func (s *Service) applyRetryConfig(cfg *config.Config) {
	if s == nil || s.coreManager == nil || cfg == nil {
		return
	}
	maxInterval := time.Duration(cfg.MaxRetryInterval) * time.Second
	s.coreManager.SetRetryConfig(cfg.RequestRetry, maxInterval, cfg.MaxRetryCredentials)
	s.coreManager.SetMaxRetryCredentialsPerProvider(cfg.MaxRetryCredentialsPerProvider)
}

func openAICompatInfoFromAuth(a *coreauth.Auth) (providerKey string, compatName string, ok bool) {
	if a == nil {
		return "", "", false
	}
	if len(a.Attributes) > 0 {
		providerKey = strings.TrimSpace(a.Attributes["provider_key"])
		compatName = strings.TrimSpace(a.Attributes["compat_name"])
		if compatName != "" {
			if providerKey == "" {
				providerKey = compatName
			}
			return strings.ToLower(providerKey), compatName, true
		}
	}
	if strings.EqualFold(strings.TrimSpace(a.Provider), "openai-compatibility") {
		return "openai-compatibility", strings.TrimSpace(a.Label), true
	}
	return "", "", false
}

func (s *Service) ensureExecutorsForAuth(a *coreauth.Auth) {
	s.ensureExecutorsForAuthWithMode(a, false)
}

func (s *Service) ensureExecutorsForAuthWithMode(a *coreauth.Auth, forceReplace bool) {
	if s == nil || s.coreManager == nil || a == nil {
		return
	}
	providerName := strings.ToLower(strings.TrimSpace(a.Provider))
	if providerName == "codex" {
		if !forceReplace {
			existingExecutor, hasExecutor := s.coreManager.Executor("codex")
			if hasExecutor {
				_, isCodexAutoExecutor := existingExecutor.(*executor.CodexAutoExecutor)
				if isCodexAutoExecutor {
					return
				}
			}
		}
		s.coreManager.RegisterExecutor(executor.NewCodexAutoExecutor(s.cfg))
		return
	}
	if providerName == "xai" {
		if !forceReplace {
			existingExecutor, hasExecutor := s.coreManager.Executor("xai")
			if hasExecutor {
				_, isXAIAutoExecutor := existingExecutor.(*executor.XAIAutoExecutor)
				if isXAIAutoExecutor {
					return
				}
			}
		}
		s.coreManager.RegisterExecutor(executor.NewXAIAutoExecutor(s.cfg))
		return
	}
	// Skip disabled auth entries when (re)binding executors.
	// Disabled auths can linger during config reloads (e.g., removed OpenAI-compat entries)
	// and must not override active provider executors.
	if a.Disabled {
		return
	}
	if compatProviderKey, _, isCompat := openAICompatInfoFromAuth(a); isCompat {
		if compatProviderKey == "" {
			compatProviderKey = strings.ToLower(strings.TrimSpace(a.Provider))
		}
		if compatProviderKey == "" {
			compatProviderKey = "openai-compatibility"
		}
		s.coreManager.RegisterExecutor(executor.NewOpenAICompatExecutor(compatProviderKey, s.cfg))
		return
	}
	switch strings.ToLower(a.Provider) {
	case "gemini":
		s.coreManager.RegisterExecutor(executor.NewGeminiExecutor(s.cfg))
	case "vertex":
		s.coreManager.RegisterExecutor(executor.NewGeminiVertexExecutor(s.cfg))
	case "gemini-cli":
		s.coreManager.RegisterExecutor(executor.NewGeminiCLIExecutor(s.cfg))
	case "aistudio":
		if s.wsGateway != nil {
			s.coreManager.RegisterExecutor(executor.NewAIStudioExecutor(s.cfg, a.ID, s.wsGateway))
		}
		return
	case "antigravity":
		s.coreManager.RegisterExecutor(executor.NewAntigravityExecutor(s.cfg))
	case "claude":
		s.coreManager.RegisterExecutor(executor.NewClaudeExecutor(s.cfg))
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		s.coreManager.RegisterExecutor(executor.NewKimiExecutor(s.cfg))
	case "kiro":
		s.coreManager.RegisterExecutor(executor.NewKiroExecutor(s.cfg))
	case "kilo":
		s.coreManager.RegisterExecutor(executor.NewKiloExecutor(s.cfg))
	case "commandcode":
		s.coreManager.RegisterExecutor(executor.NewCommandCodeExecutor(s.cfg))
	case "cursor":
		s.coreManager.RegisterExecutor(executor.NewCursorExecutor(s.cfg))
	case "github-copilot":
		s.coreManager.RegisterExecutor(executor.NewGitHubCopilotExecutor(s.cfg))
	case "codebuddy":
		s.coreManager.RegisterExecutor(executor.NewCodeBuddyExecutor(s.cfg))
	case "codebuddy-ai":
		s.coreManager.RegisterExecutor(executor.NewCodeBuddyAIExecutor(s.cfg))
	case "codearts":
		s.coreManager.RegisterExecutor(executor.NewCodeArtsExecutor(s.cfg))
	case "joycode":
		s.coreManager.RegisterExecutor(executor.NewJoyCodeExecutor(s.cfg))
	case "gitlab":
		s.coreManager.RegisterExecutor(executor.NewGitLabExecutor(s.cfg))
	case "bt":
		s.coreManager.RegisterExecutor(executor.NewBTExecutor(s.cfg))
	case "freebuff":
		s.coreManager.RegisterExecutor(executor.NewFreebuffExecutor(s.cfg))
	case "devin":
		s.coreManager.RegisterExecutor(executor.NewDevinExecutor(s.cfg))
	case "lobsterai":
		s.coreManager.RegisterExecutor(executor.NewLobsterAIExecutor(s.cfg))
	case "alysis":
		s.coreManager.RegisterExecutor(executor.NewAlysisExecutor(s.cfg))
	case "qwenwork":
		s.coreManager.RegisterExecutor(executor.NewQwenworkExecutor(s.cfg))
	case "meta":
		s.coreManager.RegisterExecutor(executor.NewMetaExecutor(s.cfg))
	case "qoder":
		qoderExecutor := executor.NewQoderExecutor(s.cfg)
		qoderExecutor.SetAuthMetadataUpdater(func(ctx context.Context, id string, updates map[string]any, deletes []string) error {
			_, err := s.coreManager.MergeMetadata(ctx, id, updates, deletes)
			return err
		})
		s.coreManager.RegisterExecutor(qoderExecutor)
	default:
		providerKey := strings.ToLower(strings.TrimSpace(a.Provider))
		if providerKey == "" {
			providerKey = "openai-compatibility"
		}
		s.coreManager.RegisterExecutor(executor.NewOpenAICompatExecutor(providerKey, s.cfg))
	}
}

func (s *Service) registerResolvedModelsForAuth(a *coreauth.Auth, providerKey string, models []*ModelInfo) {
	if a == nil || a.ID == "" {
		return
	}
	if len(models) == 0 {
		GlobalModelRegistry().UnregisterClient(a.ID)
		return
	}
	GlobalModelRegistry().RegisterClient(a.ID, providerKey, models)
}

// rebindExecutors refreshes provider executors so they observe the latest configuration.
func (s *Service) rebindExecutors() {
	if s == nil || s.coreManager == nil {
		return
	}
	auths := s.coreManager.List()
	// Re-run proxy hygiene on every config/auth reload, so a credential that
	// loses its proxy or a changed global proxy is surfaced without a restart.
	warnAntigravityProxyHygiene(auths, s.configProxyURL())
	reboundCodex := false
	for _, auth := range auths {
		if auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
			if reboundCodex {
				continue
			}
			reboundCodex = true
		}
		s.ensureExecutorsForAuthWithMode(auth, true)
	}
}

// configProxyURL returns the current global proxy-url under the config lock.
func (s *Service) configProxyURL() string {
	if s == nil {
		return ""
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfg == nil {
		return ""
	}
	return s.cfg.ProxyURL
}

func (s *Service) syncCodexConfig() error {
	if s == nil {
		return fmt.Errorf("service is nil")
	}
	s.configSyncMu.Lock()
	defer s.configSyncMu.Unlock()

	newCfg, errLoadConfig := config.LoadConfig(s.configPath)
	if errLoadConfig != nil {
		return fmt.Errorf("load config: %w", errLoadConfig)
	}
	s.cfgMu.RLock()
	if s.cfg != nil && s.cfg.Home.Enabled {
		newCfg.Home = s.cfg.Home
	}
	s.cfgMu.RUnlock()
	desired, errDesired := synthesizeConfigAuths(newCfg)
	if errDesired != nil {
		return errDesired
	}
	if s.coreManager == nil {
		return fmt.Errorf("core auth manager unavailable")
	}

	s.applyConfigUpdate(newCfg)
	if s.watcher != nil {
		s.watcher.SyncConfig(newCfg)
	} else {
		s.reconcileConfigAuths(desired)
	}
	return s.validateCodexConfigAuths(desired)
}

func synthesizeConfigAuths(cfg *config.Config) (map[string]*coreauth.Auth, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is nil")
	}
	ctx := &synthesizer.SynthesisContext{
		Config:      cfg,
		AuthDir:     cfg.AuthDir,
		Now:         time.Now(),
		IDGenerator: synthesizer.NewStableIDGenerator(),
	}
	auths, errSynthesize := synthesizer.NewConfigSynthesizer().Synthesize(ctx)
	if errSynthesize != nil {
		return nil, fmt.Errorf("synthesize config auths: %w", errSynthesize)
	}
	out := make(map[string]*coreauth.Auth, len(auths))
	for _, auth := range auths {
		if auth != nil && strings.HasPrefix(auth.Attributes["source"], "config:") {
			out[auth.ID] = auth
		}
	}
	return out, nil
}

func (s *Service) reconcileConfigAuths(desired map[string]*coreauth.Auth) {
	ctx := coreauth.WithSkipPersist(context.Background())
	for _, auth := range desired {
		s.applyCoreAuthAddOrUpdate(ctx, auth)
	}
	for _, auth := range s.coreManager.List() {
		if auth == nil || !strings.HasPrefix(auth.Attributes["source"], "config:") {
			continue
		}
		if _, ok := desired[auth.ID]; !ok {
			s.applyCoreAuthRemoval(ctx, auth.ID)
		}
	}
}

func (s *Service) validateCodexConfigAuths(desired map[string]*coreauth.Auth) error {
	for id, expected := range desired {
		if !strings.EqualFold(strings.TrimSpace(expected.Provider), "codex") {
			continue
		}
		auth, ok := s.coreManager.GetByID(id)
		if !ok || auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled {
			return fmt.Errorf("Codex auth %s was not applied", id)
		}
	}
	return nil
}

func (s *Service) applyConfigUpdate(newCfg *config.Config) {
	if s == nil {
		return
	}

	s.configUpdateMu.Lock()
	defer s.configUpdateMu.Unlock()

	previousStrategy := ""
	var previousSessionAffinity bool
	var previousSessionAffinityTTL string
	s.cfgMu.RLock()
	if s.cfg != nil {
		previousStrategy = strings.ToLower(strings.TrimSpace(s.cfg.Routing.Strategy))
		previousSessionAffinity = s.cfg.Routing.SessionAffinity
		previousSessionAffinityTTL = s.cfg.Routing.SessionAffinityTTL
	}
	s.cfgMu.RUnlock()

	if newCfg == nil {
		s.cfgMu.RLock()
		newCfg = s.cfg
		s.cfgMu.RUnlock()
	}
	if newCfg == nil {
		return
	}

	nextStrategy := strings.ToLower(strings.TrimSpace(newCfg.Routing.Strategy))
	normalizeStrategy := func(strategy string) string {
		switch strategy {
		case "fill-first", "fillfirst", "ff":
			return "fill-first"
		default:
			return "round-robin"
		}
	}
	previousStrategy = normalizeStrategy(previousStrategy)
	nextStrategy = normalizeStrategy(nextStrategy)

	nextSessionAffinity := newCfg.Routing.SessionAffinity
	nextSessionAffinityTTL := newCfg.Routing.SessionAffinityTTL

	selectorChanged := previousStrategy != nextStrategy ||
		previousSessionAffinity != nextSessionAffinity ||
		previousSessionAffinityTTL != nextSessionAffinityTTL

	if s.coreManager != nil && selectorChanged {
		var selector coreauth.Selector
		switch nextStrategy {
		case "fill-first":
			selector = &coreauth.FillFirstSelector{}
		default:
			selector = &coreauth.RoundRobinSelector{}
		}

		if nextSessionAffinity {
			ttl := time.Hour
			if ttlStr := strings.TrimSpace(nextSessionAffinityTTL); ttlStr != "" {
				if parsed, err := time.ParseDuration(ttlStr); err == nil && parsed > 0 {
					ttl = parsed
				}
			}
			selector = coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
				Fallback: selector,
				TTL:      ttl,
			})
		}

		s.coreManager.SetSelector(selector)
	}

	s.applyRetryConfig(newCfg)
	s.applyPprofConfig(newCfg)
	clauderesponses.SetClientToolSearchEnabled(newCfg.Claude.ToolSearch)
	if s.server != nil {
		s.server.UpdateClients(newCfg)
	}
	if errValidate := newCfg.Models.Validate(); errValidate != nil {
		log.WithError(errValidate).Warn("rejected invalid model catalog sources")
		return
	}
	s.cfgMu.Lock()
	s.cfg = newCfg
	s.cfgMu.Unlock()
	registry.UpdateModelCatalogSources(newCfg.Models, newCfg.Home.Enabled)
	if s.coreManager != nil {
		s.coreManager.SetConfig(newCfg)
		s.coreManager.SetOAuthModelAlias(newCfg.OAuthModelAlias)
	}
	if newCfg.Home.Enabled {
		s.registerHomeExecutors()
	}
	s.rebindExecutors()
}

func forceHomeRuntimeConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	cfg.APIKeys = nil
	cfg.UsageStatisticsEnabled = true
	cfg.DisableCooling = true
	cfg.WebsocketAuth = false
	cfg.EnableGeminiCLIEndpoint = false
	cfg.RemoteManagement.AllowRemote = false
	cfg.RemoteManagement.DisableControlPanel = true
}

func (s *Service) registerHomeExecutors() {
	if s == nil || s.coreManager == nil || s.cfg == nil {
		return
	}

	// Register baseline executors so home-dispatched auth entries can execute without
	// requiring any local auth-dir credentials.
	s.coreManager.RegisterExecutor(executor.NewCodexAutoExecutor(s.cfg))
	s.coreManager.RegisterExecutor(executor.NewClaudeExecutor(s.cfg))
	s.coreManager.RegisterExecutor(executor.NewGeminiExecutor(s.cfg))
	s.coreManager.RegisterExecutor(executor.NewGeminiVertexExecutor(s.cfg))
	s.coreManager.RegisterExecutor(executor.NewGeminiCLIExecutor(s.cfg))
	s.coreManager.RegisterExecutor(executor.NewAIStudioExecutor(s.cfg, "", s.wsGateway))
	s.coreManager.RegisterExecutor(executor.NewAntigravityExecutor(s.cfg))
	s.coreManager.RegisterExecutor(executor.NewKimiExecutor(s.cfg))
	s.coreManager.RegisterExecutor(executor.NewOpenAICompatExecutor("openai-compatibility", s.cfg))
}

func (s *Service) applyHomeOverlay(remoteCfg *config.Config) {
	if s == nil || remoteCfg == nil {
		return
	}

	s.cfgMu.RLock()
	baseCfg := s.cfg
	s.cfgMu.RUnlock()
	if baseCfg == nil {
		return
	}

	merged := *remoteCfg
	merged.Host = baseCfg.Host
	merged.Port = baseCfg.Port
	merged.TLS = baseCfg.TLS
	merged.Home = baseCfg.Home
	forceHomeRuntimeConfig(&merged)

	logHomeConfigChanges(baseCfg, &merged)
	s.applyConfigUpdate(&merged)
}

func logHomeConfigChanges(oldCfg, newCfg *config.Config) {
	if oldCfg == nil || newCfg == nil || !newCfg.Home.Enabled || (!oldCfg.Debug && !newCfg.Debug) {
		return
	}

	details := diff.BuildConfigChangeDetails(oldCfg, newCfg)
	if len(details) == 0 {
		return
	}

	if newCfg.Debug && !log.IsLevelEnabled(log.DebugLevel) {
		util.SetLogLevel(newCfg)
	}

	log.Debugf("home config changes detected:")
	for _, detail := range details {
		log.Debugf("  %s", detail)
	}
}

func (s *Service) startHomeUsageForwarder(ctx context.Context, client *home.Client) {
	if s == nil || client == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sleep := func(d time.Duration) bool {
		if d <= 0 {
			return true
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	}

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			if !client.HeartbeatOK() {
				if !sleep(time.Second) {
					return
				}
				continue
			}

			items := redisqueue.PopOldest(64)
			if len(items) == 0 {
				if !sleep(500 * time.Millisecond) {
					return
				}
				continue
			}

			for i := range items {
				if errPush := client.LPushUsage(ctx, items[i]); errPush != nil {
					for j := i; j < len(items); j++ {
						redisqueue.Enqueue(items[j])
					}
					if !sleep(time.Second) {
						return
					}
					break
				}
			}
		}
	}()
}

func (s *Service) startHomeSubscriber(ctx context.Context) {
	if s == nil {
		return
	}
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	if cfg == nil || !cfg.Home.Enabled {
		return
	}

	if s.homeCancel != nil {
		s.homeCancel()
		s.homeCancel = nil
	}
	if s.homeClient != nil {
		s.homeClient.Close()
		s.homeClient = nil
	}

	homeCtx := ctx
	if homeCtx == nil {
		homeCtx = context.Background()
	}
	homeCtx, cancel := context.WithCancel(homeCtx)
	s.homeCancel = cancel

	client := home.New(cfg.Home, cfg.Timeouts.HomeRedisOperationSeconds, cfg.Timeouts.HomeSubscriptionReceiveSeconds)
	s.homeClient = client
	home.SetCurrent(client)

	go client.StartConfigSubscriber(homeCtx, func(raw []byte) error {
		parsed, err := config.ParseConfigBytes(raw)
		if err != nil {
			log.Warnf("failed to parse home config payload: %v", err)
			return err
		}
		s.applyHomeOverlay(parsed)
		return nil
	})
	s.startHomeUsageForwarder(homeCtx, client)
}

// Run starts the service and blocks until the context is cancelled or the server stops.
// It initializes all components including authentication, file watching, HTTP server,
// and starts processing requests. The method blocks until the context is cancelled.
//
// Parameters:
//   - ctx: The context for controlling the service lifecycle
//
// Returns:
//   - error: An error if the service fails to start or run
func (s *Service) Run(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("cliproxy: service is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	usage.StartDefault(ctx)

	s.startModelCatalogUpdaters(ctx)

	// Start the periodic Grok CLI version updater with the configured outbound
	// proxy so npm registry lookups follow the same egress path as upstream calls.
	proxyURL := ""
	if s.cfg != nil {
		proxyURL = s.cfg.ProxyURL
	}
	executor.StartXAIVersionUpdater(ctx, proxyURL)

	// The Antigravity Hub manifest fetch follows the same egress path. The proxy
	// provider is read per fetch so a hot-reloaded proxy-url takes effect without
	// restarting the updater.
	misc.SetAntigravityVersionProxyProvider(func() string {
		s.cfgMu.Lock()
		cfg := s.cfg
		s.cfgMu.Unlock()
		if cfg == nil {
			return ""
		}
		return cfg.ProxyURL
	})

	homeEnabled := s.cfg != nil && s.cfg.Home.Enabled
	if homeEnabled {
		forceHomeRuntimeConfig(s.cfg)
		redisqueue.SetUsageStatisticsEnabled(true)
	}

	defer func() {
		// Instantiate the shutdown context here so the deadline is fresh at exit
		// time instead of having been consumed while the service was running.
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		if errShutdown := s.Shutdown(shutdownCtx); errShutdown != nil {
			log.Errorf("service shutdown returned error: %v", errShutdown)
		}
	}()

	// Create the server early. If a pre-bound listener exists (from main.go, created
	// before database migration for PaaS platforms like Vercel), attach it so the
	// port is already open. Otherwise, keep original behavior: port binds after
	// initialization completes in StartWithReady().
	s.server = api.NewServer(s.cfg, s.coreManager, s.accessManager, s.configPath, s.serverOptions...)

	if s.earlyListener != nil {
		s.server.SetEarlyListener(s.earlyListener)
		log.Info("Using pre-bound TCP listener (port open before database migration)")
	}

	if !homeEnabled {
		if errEnsureAuthDir := s.ensureAuthDir(); errEnsureAuthDir != nil {
			return errEnsureAuthDir
		}
	}

	s.applyRetryConfig(s.cfg)

	if s.coreManager != nil && !homeEnabled {
		if errLoad := s.coreManager.Load(ctx); errLoad != nil {
			log.Warnf("failed to load auth store: %v", errLoad)
		}
	}

	if !homeEnabled {
		tokenResult, err := s.tokenProvider.Load(ctx, s.cfg)
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		if tokenResult == nil {
			tokenResult = &TokenClientResult{}
		}

		apiKeyResult, err := s.apiKeyProvider.Load(ctx, s.cfg)
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		if apiKeyResult == nil {
			apiKeyResult = &APIKeyClientResult{}
		}
	}

	// legacy clients removed; no caches to refresh

	// handlers no longer depend on legacy clients; pass nil slice initially
	// NOTE: s.server was already created early (before heavy init) for BindEarly().
	// Set callback to refresh model registrations when OAuthModelAlias is updated
	s.server.SetOnOAuthModelAliasUpdated(s.RefreshAllModelRegistrations)
	// OAuthSettings overrides also change registered model information
	s.server.SetOnOAuthSettingsUpdated(s.RefreshAllModelRegistrations)
	s.server.SetOnCodexConfigUpdated(s.syncCodexConfig)

	// Set usage service if database is configured
	if db := usage.DefaultManager().GetDB(); db != nil {
		s.server.SetUsageService(service.NewUsageService(db))
		s.server.SetPricingService(service.NewPricingService(db))
		maintenance := keeperapp.NewStorageCleanupRunner(service.NewLocalSyncService(db))
		go func() {
			if err := maintenance.Run(ctx); err != nil {
				log.Errorf("usage storage cleanup stopped: %v", err)
			}
		}()
		log.Info("usage service initialized for management API")
	}

	if s.authManager == nil {
		s.authManager = newDefaultAuthManager()
	}

	if s.server != nil {
		s.server.SetSDKAuthManager(s.authManager)
	}
	if homeEnabled {
		s.startHomeSubscriber(ctx)
	}

	s.ensureWebsocketGateway()
	if s.server != nil && s.wsGateway != nil {
		s.server.AttachWebsocketRoute(s.wsGateway.Path(), s.wsGateway.Handler())
		s.server.SetWebsocketAuthChangeHandler(func(oldEnabled, newEnabled bool) {
			if oldEnabled == newEnabled {
				return
			}
			if !oldEnabled && newEnabled {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if errStop := s.wsGateway.Stop(ctx); errStop != nil {
					log.Warnf("failed to reset websocket connections after ws-auth change %t -> %t: %v", oldEnabled, newEnabled, errStop)
					return
				}
				log.Debugf("ws-auth enabled; existing websocket sessions terminated to enforce authentication")
				return
			}
			log.Debugf("ws-auth disabled; existing websocket sessions remain connected")
		})
	}

	if homeEnabled {
		s.registerHomeExecutors()
		// Home mode does not expose in-process Redis RESP usage output; usage is forwarded to home instead.
		redisqueue.SetEnabled(true)
	}

	if s.hooks.OnBeforeStart != nil {
		s.hooks.OnBeforeStart(s.cfg)
	}

	// Surface Antigravity egress hygiene once at startup (and again on every
	// config/auth reload) so bare or shared egress IPs are visible to the operator.
	if s.coreManager != nil {
		warnAntigravityProxyHygiene(s.coreManager.List(), s.configProxyURL())
	}

	// Register callback for startup and periodic model catalog refresh.
	// When remote model definitions change, re-register models for affected providers.
	// This intentionally rebuilds per-auth model availability from the latest catalog
	// snapshot instead of preserving prior registry suppression state.
	registry.SetModelRefreshCallback(func(changedProviders []string) {
		if s == nil || s.coreManager == nil || len(changedProviders) == 0 {
			return
		}

		providerSet := make(map[string]bool, len(changedProviders))
		for _, p := range changedProviders {
			norm := strings.ToLower(strings.TrimSpace(p))
			if norm != "" {
				providerSet[norm] = true
				switch norm {
				case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
					providerSet["kimi"] = true
					providerSet["kimi-ai"] = true
					providerSet["kimi.ai"] = true
					providerSet["kimi.com"] = true
				}
			}
		}

		auths := s.coreManager.List()
		refreshed := 0
		for _, item := range auths {
			if item == nil || item.ID == "" {
				continue
			}
			auth, ok := s.coreManager.GetByID(item.ID)
			if !ok || auth == nil || auth.Disabled {
				continue
			}
			provider := strings.ToLower(strings.TrimSpace(auth.Provider))
			if !providerSet[provider] {
				continue
			}
			if s.refreshModelRegistrationForAuth(auth) {
				refreshed++
			}
		}

		if refreshed > 0 {
			log.Infof("re-registered models for %d auth(s) due to model catalog changes: %v", refreshed, changedProviders)
		}
	})

	s.serverErr = make(chan error, 1)
	serverReady := make(chan struct{})
	go func() {
		s.serverErr <- s.server.StartWithReady(serverReady)
	}()

	select {
	case <-serverReady:
		fmt.Printf("API server started successfully on: %s:%d\n", s.cfg.Host, s.cfg.Port)
	case errServer := <-s.serverErr:
		return errServer
	case <-ctx.Done():
		return ctx.Err()
	}

	s.applyPprofConfig(s.cfg)

	if s.hooks.OnAfterStart != nil {
		s.hooks.OnAfterStart(s)
	}

	if !homeEnabled {
		var watcherWrapper *WatcherWrapper
		reloadCallback := func(newCfg *config.Config) { s.applyConfigUpdate(newCfg) }

		watcherWrapper, errCreate := s.watcherFactory(s.configPath, s.cfg.AuthDir, reloadCallback)
		if errCreate != nil {
			return fmt.Errorf("cliproxy: failed to create watcher: %w", errCreate)
		}
		s.watcher = watcherWrapper
		if s.server != nil {
			s.server.SetInvalidAuthSnapshot(watcherWrapper.SnapshotInvalidAuths)
		}
		s.ensureAuthUpdateQueue(ctx)
		if s.authUpdates != nil {
			watcherWrapper.SetAuthUpdateQueue(s.authUpdates)
		}
		watcherWrapper.SetConfig(s.cfg)

		// Connect the Kiro background refresh callback to the watcher so refreshed
		// tokens update in-memory auth objects immediately after persistence.
		kiroauth.GetRefreshManager().SetOnTokenRefreshed(func(tokenID string, tokenData *kiroauth.KiroTokenData) {
			if tokenData == nil || watcherWrapper == nil {
				return
			}
			log.Debugf("kiro refresh callback: notifying watcher for token %s", tokenID)
			watcherWrapper.NotifyTokenRefreshed(tokenID, tokenData.AccessToken, tokenData.RefreshToken, tokenData.ExpiresAt)
		})
		log.Debug("kiro: connected background refresh callback to watcher")

		watcherCtx, watcherCancel := context.WithCancel(context.Background())
		s.watcherCancel = watcherCancel
		if errStart := watcherWrapper.Start(watcherCtx); errStart != nil {
			return fmt.Errorf("cliproxy: failed to start watcher: %w", errStart)
		}
		log.Info("file watcher started for config and auth directory changes")
	}
	// Prefer core auth manager auto refresh if available.
	if s.coreManager != nil && !homeEnabled {
		interval := 15 * time.Minute
		s.coreManager.StartAutoRefresh(context.Background(), interval)
		go s.runQoderModelRefresh(ctx)
		log.Infof("core auth auto-refresh started (interval=%s)", interval)
	}

	select {
	case <-ctx.Done():
		log.Debug("service context cancelled, shutting down...")
		return ctx.Err()
	case errServer := <-s.serverErr:
		return errServer
	}
}

// Shutdown stops background workers and immediately closes the HTTP server.
// It ensures all resources are properly cleaned up and connections are closed.
// The shutdown is idempotent and can be called multiple times safely.
//
// Parameters:
//   - ctx: The context for controlling the shutdown timeout
//
// Returns:
//   - error: An error if shutdown fails
func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	var shutdownErr error
	s.shutdownOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}

		if s.homeCancel != nil {
			s.homeCancel()
			s.homeCancel = nil
		}
		if s.homeClient != nil {
			s.homeClient.Close()
			s.homeClient = nil
		}
		home.ClearCurrent()

		if s.server != nil {
			if errStopAccepting := s.server.StopAccepting(); errStopAccepting != nil {
				log.Errorf("failed to stop accepting API connections: %v", errStopAccepting)
				shutdownErr = errStopAccepting
			}
		}

		// legacy refresh loop removed; only stopping core auth manager below

		if s.watcherCancel != nil {
			s.watcherCancel()
		}
		if s.coreManager != nil {
			s.coreManager.StopAutoRefresh()
		}
		if s.watcher != nil {
			if err := s.watcher.Stop(); err != nil {
				log.Errorf("failed to stop file watcher: %v", err)
				shutdownErr = err
			}
		}
		if s.wsGateway != nil {
			if err := s.wsGateway.Stop(ctx); err != nil {
				log.Errorf("failed to stop websocket gateway: %v", err)
				if shutdownErr == nil {
					shutdownErr = err
				}
			}
		}
		if s.authQueueStop != nil {
			s.authQueueStop()
			s.authQueueStop = nil
		}

		if errShutdownPprof := s.shutdownPprof(ctx); errShutdownPprof != nil {
			log.Errorf("failed to stop pprof server: %v", errShutdownPprof)
			if shutdownErr == nil {
				shutdownErr = errShutdownPprof
			}
		}

		// no legacy clients to persist

		if s.server != nil {
			// Server.Stop closes listeners and connections immediately; no extra
			// draining timeout is needed on top of the caller-provided context.
			if errStop := s.server.Stop(ctx); errStop != nil {
				log.Errorf("error stopping API server: %v", errStop)
				if shutdownErr == nil {
					shutdownErr = errStop
				}
			}
		}

		usage.StopDefault()
	})
	return shutdownErr
}

func (s *Service) ensureAuthDir() error {
	info, err := os.Stat(s.cfg.AuthDir)
	if err != nil {
		if os.IsNotExist(err) {
			if mkErr := os.MkdirAll(s.cfg.AuthDir, 0o755); mkErr != nil {
				return fmt.Errorf("cliproxy: failed to create auth directory %s: %w", s.cfg.AuthDir, mkErr)
			}
			log.Infof("created missing auth directory: %s", s.cfg.AuthDir)
			return nil
		}
		return fmt.Errorf("cliproxy: error checking auth directory %s: %w", s.cfg.AuthDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("cliproxy: auth path exists but is not a directory: %s", s.cfg.AuthDir)
	}
	return nil
}

// startModelCatalogUpdaters applies the same catalog policy for SDK and CLI users.
func (s *Service) startModelCatalogUpdaters(ctx context.Context) {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	if cfg != nil {
		registry.StartModelCatalogUpdaters(ctx, cfg.Models, cfg.Home.Enabled)
	}
}

// registerModelsForAuth (re)binds provider models in the global registry using the core auth ID as client identifier.
func (s *Service) registerModelsForAuth(a *coreauth.Auth) {
	if a == nil || a.ID == "" {
		return
	}
	if a.Disabled {
		s.clearQoderContractsForAuth(a)
		GlobalModelRegistry().UnregisterClient(a.ID)
		return
	}
	authKind := strings.ToLower(strings.TrimSpace(a.Attributes["auth_kind"]))
	if authKind == "" {
		if kind, _ := a.AccountInfo(); strings.EqualFold(kind, "api_key") {
			authKind = "apikey"
		}
	}
	if a.Attributes != nil {
		if v := strings.TrimSpace(a.Attributes["gemini_virtual_primary"]); strings.EqualFold(v, "true") {
			s.clearQoderContractsForAuth(a)
			GlobalModelRegistry().UnregisterClient(a.ID)
			return
		}
	}
	// Unregister legacy client ID (if present) to avoid double counting
	if a.Runtime != nil {
		if idGetter, ok := a.Runtime.(interface{ GetClientID() string }); ok {
			if rid := idGetter.GetClientID(); rid != "" && rid != a.ID {
				GlobalModelRegistry().UnregisterClient(rid)
			}
		}
	}
	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatProviderKey, compatDisplayName, compatDetected := openAICompatInfoFromAuth(a)
	if compatDetected {
		provider = "openai-compatibility"
	}
	if provider != "qoder" {
		executor.ClearQoderRuntimeState(a.ID)
	}
	excluded := s.oauthExcludedModels(provider, authKind)
	// The synthesizer pre-merges per-account and global exclusions into the "excluded_models" attribute.
	// If this attribute is present, it represents the complete list of exclusions and overrides the global config.
	if a.Attributes != nil {
		if val, ok := a.Attributes["excluded_models"]; ok && strings.TrimSpace(val) != "" {
			excluded = strings.Split(val, ",")
		}
	}
	var models []*ModelInfo
	switch provider {
	case "gemini":
		models = registry.GetGeminiModels()
		if entry := s.resolveConfigGeminiKey(a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildGeminiConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "vertex":
		// Vertex AI Gemini supports the same model identifiers as Gemini.
		models = registry.GetGeminiVertexModels()
		if entry := s.resolveConfigVertexCompatKey(a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildVertexCompatConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "gemini-cli":
		models = registry.GetGeminiCLIModels()
	case "aistudio":
		models = registry.GetAIStudioModels()
	case "antigravity":
		models = registry.GetAntigravityModels()
		models = applyAntigravityFetchedModelCapabilities(models, s.fetchAntigravityModelCapabilityHintsForAuth(context.Background(), a))
	case "claude":
		models = registry.GetClaudeModels()
		if entry := s.resolveConfigClaudeKey(a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildClaudeConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "codex":
		codexPlanType := ""
		if a.Attributes != nil {
			codexPlanType = strings.TrimSpace(a.Attributes["plan_type"])
		}
		// API-key credentials (often custom upstream URLs) must serve exactly
		// the models the user configured: never fall back to a plan catalog,
		// which would silently inject the built-in Codex image models and
		// make them scheduling candidates.
		if authKind == "apikey" {
			if entry := s.resolveConfigCodexKey(a); entry != nil {
				models = buildCodexConfigModels(entry)
				excluded = entry.ExcludedModels
			}
			break
		}
		switch strings.ToLower(codexPlanType) {
		case "pro":
			models = registry.GetCodexProModels()
		case "plus":
			models = registry.GetCodexPlusModels()
		case "team", "business", "go":
			models = registry.GetCodexTeamModels()
		case "free":
			models = registry.GetCodexFreeModels()
		default:
			models = registry.GetCodexProModels()
		}
		if entry := s.resolveConfigCodexKey(a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildCodexConfigModelsWithBuiltins(entry, true)
			}
		}
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		models = registry.GetKimiModels()
	case "cursor":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchCursorModels(ctx, a, s.cfg)
		// Advertise Anthropic-style aliases (claude-sonnet-4-6, ...) for the
		// claude-family models Cursor actually offers, before exclusions apply.
		models = helps.ExpandCursorModelAliases(models)
	case "github-copilot":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchGitHubCopilotModels(ctx, a, s.cfg)
		hasCopilotAuto := false
		for _, model := range models {
			if model != nil && strings.EqualFold(strings.TrimSpace(model.ID), "gh-auto") {
				hasCopilotAuto = true
				break
			}
		}
		if !hasCopilotAuto {
			models = append(models, registry.GetGitHubCopilotAutoModel())
		}
	case "kiro":
		models = s.fetchKiroModels(a)
	case "kilo":
		models = executor.FetchKiloModels(context.Background(), a, s.cfg)
	case "commandcode":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchCommandCodeModels(ctx, a, s.cfg)
	case "codearts":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchCodeArtsModels(ctx, a, s.cfg)
	case "joycode":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchJoyCodeModels(ctx, a, s.cfg)
	case "gitlab":
		models = executor.GitLabModelsFromAuth(a)
	case "codebuddy":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchCodeBuddyModels(ctx, a, s.cfg)
	case "codebuddy-ai":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchCodeBuddyAIModels(ctx, a, s.cfg)
	case "bt":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchBTModels(ctx, a, s.cfg)
		if entry := s.resolveConfigBTKey(a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildBTConfigModels(entry)
			}
			excluded = entry.ExcludedModels
		}
	case "freebuff":
		models = registry.GetFreebuffModels()
	case "alysis":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchAlysisModels(ctx, a, s.cfg)
	case "meta":
		models = registry.GetMetaModels()
	case "qwenwork":
		models = registry.GetQwenworkModels()
	case "qoder":
		catalog := fetchQoderCatalog(context.Background(), a, s.cfg)
		if len(catalog.Models) > 0 {
			executor.StoreQoderModelContracts(a.ID, catalog.Contracts)
			models = catalog.Models
		} else {
			executor.ClearQoderModelContracts(a.ID)
			models = registry.GetQoderModels()
		}
	case "xai":
		models = registry.GetXAIModels()
	case "devin":
		models = registry.GetDevinModels()
	case "lobsterai":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models = executor.FetchLobsterAIModels(ctx, a, s.cfg)
	default:
		// Handle OpenAI-compatibility providers by name using config
		if s.cfg != nil {
			providerKey := provider
			compatName := strings.TrimSpace(a.Provider)
			isCompatAuth := false
			if compatDetected {
				if compatProviderKey != "" {
					providerKey = compatProviderKey
				}
				if compatDisplayName != "" {
					compatName = compatDisplayName
				}
				isCompatAuth = true
			}
			if strings.EqualFold(providerKey, "openai-compatibility") {
				isCompatAuth = true
				if a.Attributes != nil {
					if v := strings.TrimSpace(a.Attributes["compat_name"]); v != "" {
						compatName = v
					}
					if v := strings.TrimSpace(a.Attributes["provider_key"]); v != "" {
						providerKey = strings.ToLower(v)
						isCompatAuth = true
					}
				}
				if providerKey == "openai-compatibility" && compatName != "" {
					providerKey = strings.ToLower(compatName)
				}
			} else if a.Attributes != nil {
				if v := strings.TrimSpace(a.Attributes["compat_name"]); v != "" {
					compatName = v
					isCompatAuth = true
				}
				if v := strings.TrimSpace(a.Attributes["provider_key"]); v != "" {
					providerKey = strings.ToLower(v)
					isCompatAuth = true
				}
			}
			for i := range s.cfg.OpenAICompatibility {
				compat := &s.cfg.OpenAICompatibility[i]
				if compat.Disabled {
					continue
				}
				if strings.EqualFold(compat.Name, compatName) {
					isCompatAuth = true
					ms := buildOpenAICompatibilityConfigModels(compat)
					// Register and return
					if len(ms) > 0 {
						if providerKey == "" {
							providerKey = "openai-compatibility"
						}
						s.registerResolvedModelsForAuth(a, providerKey, applyModelPrefixes(ms, a.Prefix, s.cfg.ForceModelPrefix))
					} else {
						// Ensure stale registrations are cleared when model list becomes empty.
						GlobalModelRegistry().UnregisterClient(a.ID)
					}
					return
				}
			}
			if isCompatAuth {
				// No matching provider found or models removed entirely; drop any prior registration.
				GlobalModelRegistry().UnregisterClient(a.ID)
				return
			}
		}
	}
	// Exclusions are applied twice: once against raw catalog IDs (legacy
	// configs may reference them) and once after OAuth model aliasing, so
	// entries written with user-visible aliased names also match.
	models = applyExcludedModels(models, excluded)
	models = applyOAuthModelAlias(s.cfg, provider, authKind, models)
	models = applyExcludedModels(models, excluded)
	models = applyOAuthSettingsForAuth(s.cfg, provider, authKind, models)
	log.Debugf("registerModelsForAuth: provider=%s, authKind=%s, authID=%s, authProvider=%s, models=%d, compatDetected=%v", provider, authKind, a.ID, a.Provider, len(models), compatDetected)
	if len(models) > 0 {
		key := provider
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(a.Provider))
		}
		s.registerResolvedModelsForAuth(a, key, applyModelPrefixes(models, a.Prefix, s.cfg != nil && s.cfg.ForceModelPrefix))
		return
	}

	s.clearQoderContractsForAuth(a)
	GlobalModelRegistry().UnregisterClient(a.ID)
}

func (s *Service) clearQoderContractsForAuth(a *coreauth.Auth) {
	if a == nil || a.ID == "" {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(a.Provider), "qoder") {
		return
	}
	executor.ClearQoderRuntimeState(a.ID)
}

// refreshModelRegistrationForAuth re-applies the latest model registration for
// one auth and reconciles any concurrent auth changes that race with the
// refresh. Callers are expected to pre-filter provider membership.
//
// Re-registration is deliberate: registry cooldown/suspension state is treated
// as part of the previous registration snapshot and is cleared when the auth is
// rebound to the refreshed model catalog.
func (s *Service) refreshModelRegistrationForAuth(current *coreauth.Auth) bool {
	if s == nil || s.coreManager == nil || current == nil || current.ID == "" {
		return false
	}

	if !current.Disabled {
		s.ensureExecutorsForAuth(current)
	}
	s.registerModelsForAuth(current)
	s.coreManager.ReconcileRegistryModelStates(context.Background(), current.ID)

	latest, ok := s.latestAuthForModelRegistration(current.ID)
	if !ok || latest.Disabled {
		s.clearQoderContractsForAuth(current)
		GlobalModelRegistry().UnregisterClient(current.ID)
		s.coreManager.RefreshSchedulerEntry(current.ID)
		return false
	}

	// Re-apply the latest auth snapshot so concurrent auth updates cannot leave
	// stale model registrations behind. This may duplicate registration work when
	// no auth fields changed, but keeps the refresh path simple and correct.
	s.ensureExecutorsForAuth(latest)
	s.registerModelsForAuth(latest)
	s.coreManager.ReconcileRegistryModelStates(context.Background(), latest.ID)
	s.coreManager.RefreshSchedulerEntry(current.ID)
	return true
}

// latestAuthForModelRegistration returns the latest auth snapshot regardless of
// provider membership. Callers use this after a registration attempt to restore
// whichever state currently owns the client ID in the global registry.
func (s *Service) latestAuthForModelRegistration(authID string) (*coreauth.Auth, bool) {
	if s == nil || s.coreManager == nil || authID == "" {
		return nil, false
	}
	auth, ok := s.coreManager.GetByID(authID)
	if !ok || auth == nil || auth.ID == "" {
		return nil, false
	}
	return auth, true
}

func (s *Service) runQoderModelRefresh(ctx context.Context) {
	ticker := time.NewTicker(qoderModelRefreshCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshQoderModelRegistrations()
		}
	}
}

func (s *Service) refreshQoderModelRegistrations() {
	if s == nil || s.coreManager == nil {
		return
	}
	for _, item := range s.coreManager.List() {
		if item == nil || item.ID == "" || item.Disabled || !strings.EqualFold(strings.TrimSpace(item.Provider), "qoder") {
			continue
		}
		auth, ok := s.coreManager.GetByID(item.ID)
		if !ok || auth == nil || auth.Disabled || !executor.QoderModelCatalogRefreshDue(auth) {
			continue
		}
		s.refreshModelRegistrationForAuth(auth)
	}
}

// RefreshAllModelRegistrations re-registers models for all auths to apply any changes
// in OAuthModelAlias or model catalog.
func (s *Service) RefreshAllModelRegistrations() {
	if s == nil || s.coreManager == nil {
		return
	}
	auths := s.coreManager.List()
	log.Infof("refreshing model registrations for %d auths", len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		s.refreshModelRegistrationForAuth(auth)
	}
	log.Infof("finished refreshing model registrations for %d auths", len(auths))
}

func (s *Service) resolveConfigClaudeKey(auth *coreauth.Auth) *config.ClaudeKey {
	if auth == nil || s.cfg == nil {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range s.cfg.ClaudeKey {
		entry := &s.cfg.ClaudeKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && attrBase != "" {
			if strings.EqualFold(cfgKey, attrKey) && strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range s.cfg.ClaudeKey {
			entry := &s.cfg.ClaudeKey[i]
			if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) resolveConfigGeminiKey(auth *coreauth.Auth) *config.GeminiKey {
	if auth == nil || s.cfg == nil {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range s.cfg.GeminiKey {
		entry := &s.cfg.GeminiKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	return nil
}

func (s *Service) resolveConfigVertexCompatKey(auth *coreauth.Auth) *config.VertexCompatKey {
	if auth == nil || s.cfg == nil {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range s.cfg.VertexCompatAPIKey {
		entry := &s.cfg.VertexCompatAPIKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range s.cfg.VertexCompatAPIKey {
			entry := &s.cfg.VertexCompatAPIKey[i]
			if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) resolveConfigCodexKey(auth *coreauth.Auth) *config.CodexKey {
	if auth == nil || s.cfg == nil {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range s.cfg.CodexKey {
		entry := &s.cfg.CodexKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	return nil
}

func (s *Service) oauthExcludedModels(provider, authKind string) []string {
	cfg := s.cfg
	if cfg == nil {
		return nil
	}
	authKindKey := strings.ToLower(strings.TrimSpace(authKind))
	providerKey := strings.ToLower(strings.TrimSpace(provider))
	if authKindKey == "apikey" {
		return nil
	}
	return cfg.OAuthExcludedModels[providerKey]
}

func applyExcludedModels(models []*ModelInfo, excluded []string) []*ModelInfo {
	if len(models) == 0 || len(excluded) == 0 {
		return models
	}

	patterns := make([]string, 0, len(excluded))
	for _, item := range excluded {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			patterns = append(patterns, strings.ToLower(trimmed))
		}
	}
	if len(patterns) == 0 {
		return models
	}

	filtered := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := strings.ToLower(strings.TrimSpace(model.ID))
		blocked := false
		for _, pattern := range patterns {
			if matchWildcard(pattern, modelID) {
				blocked = true
				break
			}
		}
		if !blocked {
			filtered = append(filtered, model)
		}
	}
	return filtered
}

func applyModelPrefixes(models []*ModelInfo, prefix string, forceModelPrefix bool) []*ModelInfo {
	trimmedPrefix := strings.TrimSpace(prefix)
	if trimmedPrefix == "" || len(models) == 0 {
		return models
	}

	out := make([]*ModelInfo, 0, len(models)*2)
	seen := make(map[string]struct{}, len(models)*2)

	addModel := func(model *ModelInfo) {
		if model == nil {
			return
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		out = append(out, model)
	}

	for _, model := range models {
		if model == nil {
			continue
		}
		baseID := strings.TrimSpace(model.ID)
		if baseID == "" {
			continue
		}
		if strings.EqualFold(baseID, "gh-auto") && strings.EqualFold(strings.TrimSpace(model.Type), "github-copilot") {
			addModel(model)
			continue
		}
		if !forceModelPrefix || trimmedPrefix == baseID {
			addModel(model)
		}
		clone := *model
		clone.ID = trimmedPrefix + "/" + baseID
		addModel(&clone)
	}
	return out
}

// matchWildcard performs case-insensitive wildcard matching where '*' matches any substring.
func matchWildcard(pattern, value string) bool {
	if pattern == "" {
		return false
	}

	// Fast path for exact match (no wildcard present).
	if !strings.Contains(pattern, "*") {
		return pattern == value
	}

	parts := strings.Split(pattern, "*")
	// Handle prefix.
	if prefix := parts[0]; prefix != "" {
		if !strings.HasPrefix(value, prefix) {
			return false
		}
		value = value[len(prefix):]
	}

	// Handle suffix.
	if suffix := parts[len(parts)-1]; suffix != "" {
		if !strings.HasSuffix(value, suffix) {
			return false
		}
		value = value[:len(value)-len(suffix)]
	}

	// Handle middle segments in order.
	for i := 1; i < len(parts)-1; i++ {
		segment := parts[i]
		if segment == "" {
			continue
		}
		idx := strings.Index(value, segment)
		if idx < 0 {
			return false
		}
		value = value[idx+len(segment):]
	}

	return true
}

type modelEntry interface {
	GetName() string
	GetAlias() string
	GetDisplayName() string
}

type modelMaxContextLengthEntry interface {
	GetMaxContextLength() int
}

func buildConfiguredModelInfo(model modelEntry, ownedBy, modelType string, created int64, fallbackDisplayName string, userDefined bool) *ModelInfo {
	name := strings.TrimSpace(model.GetName())
	alias := strings.TrimSpace(model.GetAlias())
	if alias == "" {
		alias = name
	}
	if alias == "" {
		return nil
	}
	displayName := strings.TrimSpace(model.GetDisplayName())
	if displayName == "" {
		displayName = fallbackDisplayName
	}
	if displayName == "" {
		displayName = alias
	}
	info := &ModelInfo{
		ID:          alias,
		Object:      "model",
		Created:     created,
		OwnedBy:     ownedBy,
		Type:        modelType,
		DisplayName: displayName,
		UserDefined: userDefined,
	}
	if maxContextModel, okMaxContext := any(model).(modelMaxContextLengthEntry); okMaxContext {
		if maxContextLength := maxContextModel.GetMaxContextLength(); maxContextLength > 0 {
			info.ContextLength = maxContextLength
			info.MaxContextLength = maxContextLength
		}
	}
	return info
}

func buildOpenAICompatibilityConfigModels(compat *config.OpenAICompatibility) []*ModelInfo {
	if compat == nil || len(compat.Models) == 0 {
		return nil
	}
	now := time.Now().Unix()
	models := make([]*ModelInfo, 0, len(compat.Models))
	for i := range compat.Models {
		model := compat.Models[i]
		modelType := "openai-compatibility"
		if model.Image {
			modelType = registry.OpenAIImageModelType
		}
		info := buildConfiguredModelInfo(model, compat.Name, modelType, now, strings.TrimSpace(model.Alias), false)
		if info == nil {
			continue
		}
		thinking := model.Thinking
		if thinking == nil && !model.Image {
			thinking = &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
		}
		info.Thinking = thinking
		models = append(models, info)
	}
	return models
}

func buildConfigModels[T modelEntry](models []T, ownedBy, modelType string) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	now := time.Now().Unix()
	out := make([]*ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for i := range models {
		model := models[i]
		name := strings.TrimSpace(model.GetName())
		info := buildConfiguredModelInfo(model, ownedBy, modelType, now, name, true)
		if info == nil {
			continue
		}
		alias := info.ID
		key := strings.ToLower(alias)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if name != "" {
			if upstream := registry.LookupStaticModelInfo(name); upstream != nil && upstream.Thinking != nil {
				info.Thinking = upstream.Thinking
			}
		}
		out = append(out, info)
	}
	return out
}

func buildVertexCompatConfigModels(entry *config.VertexCompatKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "google", "vertex")
}

func buildGeminiConfigModels(entry *config.GeminiKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "google", "gemini")
}

func buildClaudeConfigModels(entry *config.ClaudeKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "anthropic", "claude")
}

func buildCodexConfigModels(entry *config.CodexKey) []*ModelInfo {
	return buildCodexConfigModelsWithBuiltins(entry, false)
}

func buildCodexConfigModelsWithBuiltins(entry *config.CodexKey, includeBuiltins bool) []*ModelInfo {
	if entry == nil {
		return nil
	}

	base := buildConfigModels(entry.Models, "openai", "openai")
	var models []*ModelInfo
	if includeBuiltins {
		models = registry.WithCodexBuiltins(base)
	} else {
		models = base
	}
	configuredDisplayNames := make(map[string]string, len(entry.Models))
	seenConfiguredModels := make(map[string]struct{}, len(entry.Models))
	for i := range entry.Models {
		model := entry.Models[i]
		alias := strings.TrimSpace(model.Alias)
		if alias == "" {
			alias = strings.TrimSpace(model.Name)
		}
		if alias == "" {
			continue
		}
		key := strings.ToLower(alias)
		if _, exists := seenConfiguredModels[key]; exists {
			continue
		}
		seenConfiguredModels[key] = struct{}{}

		displayName := strings.TrimSpace(model.DisplayName)
		if displayName != "" {
			configuredDisplayNames[key] = displayName
		}
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		if displayName, ok := configuredDisplayNames[strings.ToLower(model.ID)]; ok {
			model.DisplayName = displayName
		}
	}
	return models
}

func (s *Service) resolveConfigBTKey(auth *coreauth.Auth) *config.BTKey {
	if auth == nil || s.cfg == nil {
		return nil
	}
	var attrPhone string
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["bt_phone"].(string); ok {
			attrPhone = strings.TrimSpace(v)
		}
	}
	if attrPhone == "" && auth.Attributes != nil {
		attrPhone = strings.TrimSpace(auth.Attributes["bt_phone"])
	}
	if attrPhone == "" {
		return nil
	}
	for i := range s.cfg.BTKey {
		entry := &s.cfg.BTKey[i]
		if strings.EqualFold(strings.TrimSpace(entry.Phone), attrPhone) {
			return entry
		}
	}
	return nil
}

func buildBTConfigModels(entry *config.BTKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "bt", "bt")
}

func rewriteModelInfoName(name, oldID, newID string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return name
	}
	oldID = strings.TrimSpace(oldID)
	newID = strings.TrimSpace(newID)
	if oldID == "" || newID == "" {
		return name
	}
	if strings.EqualFold(oldID, newID) {
		return name
	}
	if strings.EqualFold(trimmed, oldID) {
		return newID
	}
	if strings.HasSuffix(trimmed, "/"+oldID) {
		prefix := strings.TrimSuffix(trimmed, oldID)
		return prefix + newID
	}
	if trimmed == "models/"+oldID {
		return "models/" + newID
	}
	return name
}

// channelAliasAutoDeriver generates auto-derived aliases from a channel's model
// catalog. It merges derived entries with user-configured aliases; configured
// entries take priority on key conflicts.
type channelAliasAutoDeriver func(configured []config.OAuthModelAlias, models []*ModelInfo) []config.OAuthModelAlias

// channelAliasAutoDerivers registers per-channel auto-derivers. A channel
// present in this map supplements user-configured aliases with entries derived
// from the fetched model catalog at registration time, so new upstream models
// become addressable without code or config changes.
var channelAliasAutoDerivers = map[string]channelAliasAutoDeriver{
	"qoder":          mergeQoderAliasesFromModels,
	"github-copilot": deriveGitHubCopilotAliases,
}

// channelsNeedingMetadataModelID lists channels whose auto-derived clones must
// carry MetadataModelID so request-time reverse resolution can map the
// client-visible alias back to the real upstream model name (the upstream API
// needs the exact model key).
var channelsNeedingMetadataModelID = map[string]bool{
	"qoder": true,
}

// deriveGitHubCopilotAliases generates GitHub Copilot aliases from the model
// catalog when no user-configured aliases exist for the channel.
func deriveGitHubCopilotAliases(configured []config.OAuthModelAlias, models []*ModelInfo) []config.OAuthModelAlias {
	if len(configured) > 0 {
		return configured
	}
	modelIDs := make([]string, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		if id := strings.TrimSpace(model.ID); id != "" {
			modelIDs = append(modelIDs, id)
		}
	}
	return internalconfig.GitHubCopilotAliasesFromModels(modelIDs)
}

func applyOAuthModelAlias(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	if cfg == nil || len(models) == 0 {
		return models
	}
	channel := coreauth.OAuthModelAliasChannel(provider, authKind)
	if channel == "" {
		return models
	}
	aliases, hasConfiguredChannel := cfg.OAuthModelAlias[channel]

	// An explicitly empty channel is a "disabled" marker: honor it and skip
	// auto-derived aliases entirely.
	if hasConfiguredChannel && len(aliases) == 0 {
		return models
	}

	if deriver, ok := channelAliasAutoDerivers[channel]; ok {
		aliases = deriver(aliases, models)
	}
	if len(aliases) == 0 {
		return models
	}

	type aliasEntry struct {
		alias       string
		displayName string
		fork        bool
	}

	forward := make(map[string][]aliasEntry, len(aliases))
	for i := range aliases {
		name := strings.TrimSpace(aliases[i].Name)
		alias := strings.TrimSpace(aliases[i].Alias)
		if name == "" || alias == "" {
			continue
		}
		if strings.EqualFold(name, alias) {
			continue
		}
		key := strings.ToLower(name)
		forward[key] = append(forward[key], aliasEntry{
			alias:       alias,
			displayName: strings.TrimSpace(aliases[i].DisplayName),
			fork:        aliases[i].Fork,
		})
	}
	if len(forward) == 0 {
		return models
	}

	out := make([]*ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		entries := forward[key]
		if len(entries) == 0 {
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, model)
			continue
		}

		keepOriginal := false
		for _, entry := range entries {
			if entry.fork {
				keepOriginal = true
				break
			}
		}
		if keepOriginal {
			if _, exists := seen[key]; !exists {
				seen[key] = struct{}{}
				out = append(out, model)
			}
		}

		addedAlias := false
		for _, entry := range entries {
			mappedID := strings.TrimSpace(entry.alias)
			if mappedID == "" {
				continue
			}
			if strings.EqualFold(mappedID, id) {
				continue
			}
			aliasKey := strings.ToLower(mappedID)
			if _, exists := seen[aliasKey]; exists {
				continue
			}
			seen[aliasKey] = struct{}{}
			clone := *model
			clone.ID = mappedID
			// Remember the upstream ID so request-time alias resolution can
			// map the client-visible alias back to the real model name.
			if channelsNeedingMetadataModelID[channel] {
				clone.MetadataModelID = id
			}
			if entry.displayName != "" {
				clone.DisplayName = entry.displayName
			}
			if clone.Name != "" {
				clone.Name = rewriteModelInfoName(clone.Name, id, mappedID)
			}
			out = append(out, &clone)
			addedAlias = true
		}

		if !keepOriginal && !addedAlias {
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, model)
		}
	}
	return out
}

// mergeQoderAliasesFromModels merges user-configured qoder aliases with entries
// auto-derived from the fetched model catalog. Auto entries map each upstream
// model's lower-cased DisplayName to its ID (e.g. "Qwen3.8-Max" →
// "qwen3.8-max"); user entries win on alias-key conflicts so manual overrides
// keep working.
func mergeQoderAliasesFromModels(configured []config.OAuthModelAlias, models []*ModelInfo) []config.OAuthModelAlias {
	refs := make([]internalconfig.QoderModelRef, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		refs = append(refs, internalconfig.QoderModelRef{ID: model.ID, DisplayName: model.DisplayName})
	}
	auto := internalconfig.QoderAliasesFromModels(refs)
	if len(auto) == 0 {
		return configured
	}
	// User-configured aliases win: skip auto entries for upstream names the
	// user already mapped, so a manual alias replaces the auto-derived one.
	userNames := make(map[string]struct{}, len(configured))
	for _, entry := range configured {
		key := strings.ToLower(strings.TrimSpace(entry.Name))
		if key == "" {
			continue
		}
		userNames[key] = struct{}{}
	}
	merged := make([]config.OAuthModelAlias, 0, len(configured)+len(auto))
	merged = append(merged, configured...)
	for _, entry := range auto {
		if _, ok := userNames[strings.ToLower(entry.Name)]; ok {
			continue
		}
		merged = append(merged, entry)
	}
	return merged
}

func applyOAuthSettings(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	return applyOAuthSettingsForAuth(cfg, provider, authKind, models)
}

func applyOAuthSettingsForAuth(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return models
	}
	channel := coreauth.OAuthModelAliasChannel(provider, authKind)
	if channel == "" {
		return models
	}
	settings := oauthSettingsForAuth(cfg, channel)
	if len(settings) == 0 {
		return models
	}
	return applyOAuthSettingEntries(settings, models)
}

func oauthSettingsForAuth(cfg *config.Config, channel string) []config.OAuthModelSetting {
	if cfg == nil || len(cfg.OAuthSettings) == 0 {
		return nil
	}
	return cfg.OAuthSettings[channel]
}

func applyOAuthSettingEntries(settings []config.OAuthModelSetting, models []*ModelInfo) []*ModelInfo {
	if len(settings) == 0 || len(models) == 0 {
		return models
	}
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		setting := config.ResolveOAuthModelSetting(settings, model.ID, model.MetadataModelID, model.Name)
		if setting != nil && setting.MaxContextLength > 0 {
			clone := *model
			clone.ContextLength = setting.MaxContextLength
			clone.MaxContextLength = setting.MaxContextLength
			out = append(out, &clone)
		} else {
			out = append(out, model)
		}
	}
	return out
}

// fetchKiroModels attempts to dynamically fetch Kiro models from the API.
// If dynamic fetch fails, it falls back to static registry.GetKiroModels().
func (s *Service) fetchKiroModels(a *coreauth.Auth) []*ModelInfo {
	if a == nil {
		log.Debug("kiro: auth is nil, using static models")
		return registry.GetKiroModels()
	}

	// Extract token data from auth attributes
	tokenData := s.extractKiroTokenData(a)
	if tokenData == nil || tokenData.AccessToken == "" {
		log.Debug("kiro: no valid token data in auth, using static models")
		return registry.GetKiroModels()
	}

	// Create KiroAuth instance
	kAuth := kiroauth.NewKiroAuth(s.cfg)
	if kAuth == nil {
		log.Warn("kiro: failed to create KiroAuth instance, using static models")
		return registry.GetKiroModels()
	}

	// Use timeout context for API call
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Attempt to fetch dynamic models
	apiModels, err := kAuth.ListAvailableModels(ctx, tokenData)
	if err != nil {
		log.Warnf("kiro: failed to fetch dynamic models: %v, using static models", err)
		return registry.GetKiroModels()
	}

	if len(apiModels) == 0 {
		log.Debug("kiro: API returned no models, using static models")
		return registry.GetKiroModels()
	}

	// Convert API models to ModelInfo
	models := convertKiroAPIModels(apiModels)

	// Generate agentic variants
	models = generateKiroAgenticVariants(models)

	log.Infof("kiro: successfully fetched %d models from API (including agentic variants)", len(models))
	return models
}

// extractKiroTokenData extracts KiroTokenData from auth attributes and metadata.
// It supports both config-based tokens (stored in Attributes) and file-based tokens (stored in Metadata).
func (s *Service) extractKiroTokenData(a *coreauth.Auth) *kiroauth.KiroTokenData {
	if a == nil {
		return nil
	}

	var accessToken, profileArn, refreshToken string

	// Priority 1: Try to get from Attributes (config.yaml source)
	if a.Attributes != nil {
		accessToken = strings.TrimSpace(a.Attributes["access_token"])
		profileArn = strings.TrimSpace(a.Attributes["profile_arn"])
		refreshToken = strings.TrimSpace(a.Attributes["refresh_token"])
	}

	// Priority 2: If not found in Attributes, try Metadata (JSON file source)
	if accessToken == "" && a.Metadata != nil {
		if at, ok := a.Metadata["access_token"].(string); ok {
			accessToken = strings.TrimSpace(at)
		}
		if pa, ok := a.Metadata["profile_arn"].(string); ok {
			profileArn = strings.TrimSpace(pa)
		}
		if rt, ok := a.Metadata["refresh_token"].(string); ok {
			refreshToken = strings.TrimSpace(rt)
		}
	}

	// access_token is required
	if accessToken == "" {
		return nil
	}

	return &kiroauth.KiroTokenData{
		AccessToken:  accessToken,
		ProfileArn:   profileArn,
		RefreshToken: refreshToken,
	}
}

// convertKiroAPIModels converts Kiro API models to ModelInfo slice.
func convertKiroAPIModels(apiModels []*kiroauth.KiroModel) []*ModelInfo {
	if len(apiModels) == 0 {
		return nil
	}

	now := time.Now().Unix()
	models := make([]*ModelInfo, 0, len(apiModels))

	for _, m := range apiModels {
		if m == nil || m.ModelID == "" {
			continue
		}

		// Create model ID with kiro- prefix
		modelID := "kiro-" + normalizeKiroModelID(m.ModelID)

		info := &ModelInfo{
			ID:                  modelID,
			Object:              "model",
			Created:             now,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         formatKiroDisplayName(m.ModelName, m.RateMultiplier),
			Description:         m.Description,
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &registry.ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
			SupportedEndpoints:  []string{"/chat/completions"},
		}

		if m.MaxInputTokens > 0 {
			info.ContextLength = m.MaxInputTokens
		}

		models = append(models, info)
	}

	return models
}

// normalizeKiroModelID normalizes a Kiro model ID by converting dots to dashes
// and removing common prefixes.
func normalizeKiroModelID(modelID string) string {
	// Remove common prefixes
	modelID = strings.TrimPrefix(modelID, "anthropic.")
	modelID = strings.TrimPrefix(modelID, "amazon.")

	// Replace dots with dashes for consistency
	modelID = strings.ReplaceAll(modelID, ".", "-")

	// Replace underscores with dashes
	modelID = strings.ReplaceAll(modelID, "_", "-")

	return strings.ToLower(modelID)
}

// formatKiroDisplayName formats the display name with rate multiplier info.
func formatKiroDisplayName(modelName string, rateMultiplier float64) string {
	if modelName == "" {
		return ""
	}

	displayName := "Kiro " + modelName
	if rateMultiplier > 0 && rateMultiplier != 1.0 {
		displayName += fmt.Sprintf(" (%.1fx credit)", rateMultiplier)
	}

	return displayName
}

// generateKiroAgenticVariants generates agentic variants for Kiro models.
// Agentic variants have optimized system prompts for coding agents.
func generateKiroAgenticVariants(models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return models
	}

	result := make([]*ModelInfo, 0, len(models)*2)
	result = append(result, models...)

	for _, m := range models {
		if m == nil {
			continue
		}

		// Skip if already an agentic variant
		if strings.HasSuffix(m.ID, "-agentic") {
			continue
		}

		// Skip auto models from agentic variant generation
		if strings.Contains(m.ID, "-auto") {
			continue
		}

		// Create agentic variant
		agentic := &ModelInfo{
			ID:                  m.ID + "-agentic",
			Object:              m.Object,
			Created:             m.Created,
			OwnedBy:             m.OwnedBy,
			Type:                m.Type,
			DisplayName:         m.DisplayName + " (Agentic)",
			Description:         m.Description + " - Optimized for coding agents (chunked writes)",
			ContextLength:       m.ContextLength,
			MaxCompletionTokens: m.MaxCompletionTokens,
			SupportedEndpoints:  m.SupportedEndpoints,
		}

		// Copy thinking support if present
		if m.Thinking != nil {
			agentic.Thinking = &registry.ThinkingSupport{
				Min:            m.Thinking.Min,
				Max:            m.Thinking.Max,
				ZeroAllowed:    m.Thinking.ZeroAllowed,
				DynamicAllowed: m.Thinking.DynamicAllowed,
			}
		}

		result = append(result, agentic)
	}

	return result
}
