// Package api provides the HTTP API server implementation for the CLI Proxy API.
// It includes the main server struct, routing setup, middleware for CORS and authentication,
// and integration with various AI API handlers (OpenAI, Claude, Gemini).
// The server supports hot-reloading of clients and configuration.
package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/access"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/access/guard"
	management "github.com/router-for-me/CLIProxyAPI/v7/internal/api/handlers/management"
	managementHandlers "github.com/router-for-me/CLIProxyAPI/v7/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api/modules"
	ampmodule "github.com/router-for-me/CLIProxyAPI/v7/internal/api/modules/amp"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codearts"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/joycode"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/codexinspection"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/githubauth"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/managementasset"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/service"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	internalwatcher "github.com/router-for-me/CLIProxyAPI/v7/internal/watcher"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers/gemini"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers/openai"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v7/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
	"gopkg.in/yaml.v3"
)

const oauthCallbackSuccessHTML = `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Authentication successful</title></head><body style="display:flex;justify-content:center;align-items:center;min-height:100vh;margin:0;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;background:#f5f5f5"><div style="text-align:center;padding:40px;background:white;border-radius:12px;box-shadow:0 2px 10px rgba(0,0,0,0.1)"><h1>✅ Authentication successful!</h1><p>You can close this tab.</p><p style="color:#666;font-size:14px">You may safely close this window or tab now.</p></div></body></html>`

var corsExposedResponseHeaders = []string{
	logging.CPATraceIDHeader,
	"X-CPA-VERSION",
	"X-CPA-COMMIT",
	"X-CPA-BUILD-DATE",
	"X-CPA-SUPPORT-PLUGIN",
	"X-CPA-HOME-VERSION",
	"X-CPA-HOME-BUILD-DATE",
	"X-Auth-Files-Count",
	"X-Auth-Files-Missing",
}

var corsExposedResponseHeadersJoined = strings.Join(corsExposedResponseHeaders, ", ")

type serverOptionConfig struct {
	extraMiddleware      []gin.HandlerFunc
	engineConfigurator   func(*gin.Engine)
	routerConfigurator   func(*gin.Engine, *handlers.BaseAPIHandler, *config.Config)
	requestLoggerFactory func(*config.Config, string) logging.RequestLogger
	localPassword        string
	keepAliveEnabled     bool
	keepAliveTimeout     time.Duration
	keepAliveOnTimeout   func()
	postAuthHook         auth.PostAuthHook
}

// ServerOption customises HTTP server construction.
type ServerOption func(*serverOptionConfig)

func defaultRequestLoggerFactory(cfg *config.Config, configPath string) logging.RequestLogger {
	configDir := filepath.Dir(configPath)
	logsDir := logging.ResolveLogDirectory(cfg)
	logger := logging.NewFileRequestLogger(cfg.RequestLog, logsDir, configDir, cfg.ErrorLogsMaxFiles)
	logger.SetHomeEnabled(cfg != nil && cfg.Home.Enabled)
	return logger
}

// WithMiddleware appends additional Gin middleware during server construction.
func WithMiddleware(mw ...gin.HandlerFunc) ServerOption {
	return func(cfg *serverOptionConfig) {
		cfg.extraMiddleware = append(cfg.extraMiddleware, mw...)
	}
}

// WithEngineConfigurator allows callers to mutate the Gin engine prior to middleware setup.
func WithEngineConfigurator(fn func(*gin.Engine)) ServerOption {
	return func(cfg *serverOptionConfig) {
		cfg.engineConfigurator = fn
	}
}

// WithRouterConfigurator appends a callback after default routes are registered.
func WithRouterConfigurator(fn func(*gin.Engine, *handlers.BaseAPIHandler, *config.Config)) ServerOption {
	return func(cfg *serverOptionConfig) {
		cfg.routerConfigurator = fn
	}
}

// WithLocalManagementPassword stores a runtime-only management password accepted for localhost requests.
func WithLocalManagementPassword(password string) ServerOption {
	return func(cfg *serverOptionConfig) {
		cfg.localPassword = password
	}
}

// WithKeepAliveEndpoint enables a keep-alive endpoint with the provided timeout and callback.
func WithKeepAliveEndpoint(timeout time.Duration, onTimeout func()) ServerOption {
	return func(cfg *serverOptionConfig) {
		if timeout <= 0 || onTimeout == nil {
			return
		}
		cfg.keepAliveEnabled = true
		cfg.keepAliveTimeout = timeout
		cfg.keepAliveOnTimeout = onTimeout
	}
}

// WithRequestLoggerFactory customises request logger creation.
func WithRequestLoggerFactory(factory func(*config.Config, string) logging.RequestLogger) ServerOption {
	return func(cfg *serverOptionConfig) {
		cfg.requestLoggerFactory = factory
	}
}

// WithPostAuthHook registers a hook to be called after auth record creation.
func WithPostAuthHook(hook auth.PostAuthHook) ServerOption {
	return func(cfg *serverOptionConfig) {
		cfg.postAuthHook = hook
	}
}

// Server represents the main API server.
// It encapsulates the Gin engine, HTTP server, handlers, and configuration.
type Server struct {
	// engine is the Gin web framework engine instance.
	engine *gin.Engine

	// server is the underlying HTTP server.
	server *http.Server

	// listenerMu guards the mux listener fields against concurrent stop/serve access.
	listenerMu sync.Mutex

	// earlyListener stores a pre-created listener from BindEarly() for StartWithReady() to reuse.
	earlyListener net.Listener

	// muxBaseListener is the shared TCP listener used to serve both HTTP and Redis protocol traffic.
	muxBaseListener net.Listener

	// muxHTTPListener receives HTTP connections selected by the multiplexer.
	muxHTTPListener *muxListener

	// handlers contains the API handlers for processing requests.
	handlers *handlers.BaseAPIHandler

	// cfgMu guards concurrent access to cfg while reloads swap the configuration.
	cfgMu sync.RWMutex

	// cfg holds the current server configuration.
	cfg *config.Config

	// oldConfigYaml stores a YAML snapshot of the previous configuration for change detection.
	// This prevents issues when the config object is modified in place by Management API.
	oldConfigYaml []byte

	// accessManager handles request authentication providers.
	accessManager *sdkaccess.Manager

	// requestLogger is the request logger instance for dynamic configuration updates.
	requestLogger logging.RequestLogger
	loggerToggle  func(bool)

	// configFilePath is the absolute path to the YAML config file for persistence.
	configFilePath string

	// currentPath is the absolute path to the current working directory.
	currentPath string

	// wsRoutes tracks registered websocket upgrade paths.
	wsRouteMu     sync.Mutex
	wsRoutes      map[string]struct{}
	wsAuthChanged func(bool, bool)
	wsAuthEnabled atomic.Bool

	// management handler
	mgmt *managementHandlers.Handler

	// ampModule is the Amp routing module for model mapping hot-reload
	ampModule *ampmodule.AmpModule

	// joyCodeOAuthHandler handles JoyCode OAuth web login callbacks on root path
	joyCodeOAuthHandler *joycode.OAuthWebHandler

	// managementRoutesRegistered tracks whether the management routes have been attached to the engine.
	managementRoutesRegistered atomic.Bool
	// managementRoutesEnabled controls whether management endpoints serve real handlers.
	managementRoutesEnabled atomic.Bool

	// envManagementSecret indicates whether MANAGEMENT_PASSWORD is configured.
	envManagementSecret bool

	localPassword string

	keepAliveEnabled   bool
	keepAliveTimeout   time.Duration
	keepAliveOnTimeout func()
	keepAliveHeartbeat chan struct{}
	keepAliveStop      chan struct{}

	// codeArtsOAuthHandler handles CodeArts OAuth web login flow.
	codeArtsOAuthHandler *codearts.OAuthWebHandler

	codexWorkerCancel context.CancelFunc

	// autoCheckinCancel stops both daily check-in workers.
	autoCheckinCancel context.CancelFunc
}

// NewServer creates and initializes a new API server instance.
// It sets up the Gin engine, middleware, routes, and handlers.
//
// Parameters:
//   - cfg: The server configuration
//   - authManager: core runtime auth manager
//   - accessManager: request authentication manager
//
// Returns:
//   - *Server: A new server instance
func NewServer(cfg *config.Config, authManager *auth.Manager, accessManager *sdkaccess.Manager, configFilePath string, opts ...ServerOption) *Server {
	optionState := &serverOptionConfig{
		requestLoggerFactory: defaultRequestLoggerFactory,
	}
	for i := range opts {
		opts[i](optionState)
	}
	// Set gin mode
	if !cfg.Debug {
		gin.SetMode(gin.ReleaseMode)
	}

	// Create gin engine
	engine := gin.New()
	if errSetTrustedProxies := engine.SetTrustedProxies(cfg.TrustedProxies); errSetTrustedProxies != nil {
		log.WithError(errSetTrustedProxies).Error("invalid trusted-proxies configuration; forwarded client IP headers will be ignored")
		if errDisableTrustedProxies := engine.SetTrustedProxies(nil); errDisableTrustedProxies != nil {
			log.WithError(errDisableTrustedProxies).Error("failed to disable trusted proxy handling")
		}
	}
	if optionState.engineConfigurator != nil {
		optionState.engineConfigurator(engine)
	}

	// Add middleware
	// Normalize SSE responses to standard CRLF line termination. Registered
	// first so the wrapping writer stays the outermost layer around any
	// writer installed by later middleware (e.g. request logging).
	engine.Use(middleware.SSELineTerminatorMiddleware())
	engine.Use(logging.GinLogrusLogger())
	engine.Use(logging.GinLogrusRecovery())
	engine.Use(logging.CPATraceIDMiddleware())
	for _, mw := range optionState.extraMiddleware {
		engine.Use(mw)
	}

	// Reject banned and blacklisted client IPs before request logging and authentication.
	authGuard := guard.InstallGlobal(
		cfg.RemoteManagement.AuthMaxFailures,
		time.Duration(cfg.RemoteManagement.AuthBanSeconds)*time.Second,
		time.Duration(cfg.RemoteManagement.AuthWindowSeconds)*time.Second,
		cfg.RemoteManagement.AuthEscalationThreshold,
	)
	guard.SetBlacklist(cfg.RemoteManagement.IPBlacklist)
	engine.Use(authGuard.Middleware())

	// LobsterAI's login portal only accepts http://127.0.0.1:<port>/auth/callback
	// as its redirect target, and the Amp module proxies the whole /auth/* tree.
	// The callback is therefore claimed by middleware (it acts only for a pending
	// LobsterAI session) instead of a route that would conflict with Amp's
	// wildcard and panic at startup.
	engine.Use(lobsterAICallbackMiddleware(cfg.AuthDir))

	// Add request logging middleware (positioned after recovery, before auth)
	// Resolve logs directory relative to the configuration file directory.
	var requestLogger logging.RequestLogger
	var toggle func(bool)
	if !cfg.CommercialMode {
		if optionState.requestLoggerFactory != nil {
			requestLogger = optionState.requestLoggerFactory(cfg, configFilePath)
		}
		if requestLogger != nil {
			engine.Use(middleware.RequestLoggingMiddleware(requestLogger))
			if setter, ok := requestLogger.(interface{ SetEnabled(bool) }); ok {
				toggle = setter.SetEnabled
			}
		}
	}

	wd, err := os.Getwd()
	if err != nil {
		wd = configFilePath
	}

	envAdminPassword, envAdminPasswordSet := os.LookupEnv("MANAGEMENT_PASSWORD")
	envAdminPassword = strings.TrimSpace(envAdminPassword)
	envManagementSecret := envAdminPasswordSet && envAdminPassword != ""

	// Create server instance
	s := &Server{
		engine:              engine,
		handlers:            handlers.NewBaseAPIHandlers(&cfg.SDKConfig, authManager),
		cfg:                 cfg,
		accessManager:       accessManager,
		requestLogger:       requestLogger,
		loggerToggle:        toggle,
		configFilePath:      configFilePath,
		currentPath:         wd,
		envManagementSecret: envManagementSecret,
		wsRoutes:            make(map[string]struct{}),
	}
	s.wsAuthEnabled.Store(cfg.WebsocketAuth)
	// CORS must be registered after Server exists so management allowlist can read s.cfg.
	// Engine-level handling is required for OPTIONS preflight: Gin group middleware does
	// not run when no OPTIONS route is registered (would otherwise 404 without CORS headers).
	engine.Use(s.corsMiddleware())
	engine.Use(s.maxRequestBodyBytesMiddleware())
	// Save initial YAML snapshot
	s.oldConfigYaml, _ = yaml.Marshal(cfg)
	s.applyAccessConfig(nil, cfg)
	if authManager != nil {
		authManager.SetRetryConfig(cfg.RequestRetry, time.Duration(cfg.MaxRetryInterval)*time.Second, cfg.MaxRetryCredentials)
	}
	githubauth.SetToken(cfg.GitHubToken)
	managementasset.SetCurrentConfig(cfg)
	auth.SetQuotaCooldownDisabled(cfg.DisableCooling)
	applySignatureCacheConfig(nil, cfg)
	// Initialize management handler
	s.mgmt = managementHandlers.NewHandler(cfg, configFilePath, authManager)
	authGuard.SetEscalation(cfg.RemoteManagement.AuthEscalationThreshold, s.mgmt.EscalateIPToBlacklist)
	if optionState.localPassword != "" {
		s.mgmt.SetLocalPassword(optionState.localPassword)
	}
	logDir := logging.ResolveLogDirectory(cfg)
	s.mgmt.SetLogDirectory(logDir)
	if optionState.postAuthHook != nil {
		s.mgmt.SetPostAuthHook(optionState.postAuthHook)
	}
	s.localPassword = optionState.localPassword

	snapshotPath := filepath.Join(filepath.Dir(cfg.AuthDir), ".management", "codex-inspection-latest.json")
	var codexSnapshotStore codexinspection.SnapshotExternalStore
	if tokenStore, ok := sdkAuth.GetTokenStore().(codexinspection.SnapshotExternalStore); ok {
		codexSnapshotStore = tokenStore
		if storePath := tokenStore.CodexInspectionSnapshotPath(); storePath != "" {
			snapshotPath = storePath
		}
	}
	codexRepo := codexinspection.NewFileSnapshotRepository(snapshotPath, codexSnapshotStore)
	codexGateway := newCodexInspectionGatewayAdapter(authManager)
	codexBaseService := codexinspection.NewService(codexRepo, codexGateway, newCodexInspectionProber(cfg, authManager))
	codexWorker := codexinspection.NewWorker(codexBaseService)
	codexService := newCodexInspectionServiceAdapter(codexRepo, codexBaseService, codexWorker)
	if snapshot, errLoad := codexService.GetSnapshot(); errLoad == nil {
		codexWorker.Reload(snapshot.Settings, snapshot.Run.NextTriggerAtMSByProvider)
	}
	codexWorkerCtx, codexWorkerCancel := context.WithCancel(context.Background())
	s.codexWorkerCancel = codexWorkerCancel
	codexWorker.Start(codexWorkerCtx)
	s.mgmt.SetCodexInspectionService(codexService)

	// Home heartbeat gate: when home is enabled, block all endpoints with 503 until the
	// subscribe-config heartbeat connection is healthy.
	engine.Use(s.homeHeartbeatMiddleware())

	// Setup routes
	s.setupRoutes()

	// Register Amp module using V2 interface with Context
	s.ampModule = ampmodule.NewLegacy(accessManager, AuthMiddleware(accessManager))
	ctx := modules.Context{
		Engine:         engine,
		BaseHandler:    s.handlers,
		Config:         cfg,
		AuthMiddleware: AuthMiddleware(accessManager),
	}
	if err := modules.RegisterModule(ctx, s.ampModule); err != nil {
		log.Errorf("Failed to register Amp module: %v", err)
	}

	// Apply additional router configurators from options
	if optionState.routerConfigurator != nil {
		optionState.routerConfigurator(engine, s.handlers, cfg)
	}

	// Register management routes when configuration or environment secrets are available,
	// or when a local management password is provided (e.g. TUI mode).
	hasManagementSecret := cfg.RemoteManagement.SecretKey != "" || envManagementSecret || s.localPassword != ""
	s.managementRoutesEnabled.Store(hasManagementSecret)
	redisqueue.SetEnabled(hasManagementSecret || (cfg != nil && cfg.Home.Enabled))
	if hasManagementSecret {
		s.registerManagementRoutes()
	}

	// === CLIProxyAPIPlus extension: Register Kiro OAuth Web routes ===
	kiroOAuthHandler := kiro.NewOAuthWebHandler(cfg)
	kiroOAuthHandler.RegisterRoutes(engine, s.localOrManagementAuthMiddleware())
	log.Info("Kiro OAuth Web routes registered at /v0/oauth/kiro/*")

	// === CLIProxyAPIPlus extension: Register CodeArts OAuth Web routes ===
	s.codeArtsOAuthHandler = codearts.NewOAuthWebHandler(cfg)
	s.codeArtsOAuthHandler.RegisterRoutes(engine, s.localOrManagementAuthMiddleware())
	s.mgmt.SetCodeArtsOAuthHandler(s.codeArtsOAuthHandler)
	s.codeArtsOAuthHandler.SetAuthSuccessCallback(func(stateID string) {
		management.CompleteOAuthSession(stateID)
		management.CompleteOAuthSessionsByProvider("codearts")
	})
	s.codeArtsOAuthHandler.SetAuthFailureCallback(func(stateID string, err error) {
		management.SetOAuthSessionError(stateID, "CodeArts login failed: "+err.Error())
	})
	log.Info("CodeArts OAuth Web routes registered at /v0/oauth/codearts/*")

	// === CLIProxyAPIPlus extension: Register JoyCode OAuth Web routes ===
	s.joyCodeOAuthHandler = joycode.NewOAuthWebHandler(cfg)
	s.joyCodeOAuthHandler.RegisterRoutes(engine, s.localOrManagementAuthMiddleware())
	s.mgmt.SetJoyCodeOAuthHandler(s.joyCodeOAuthHandler)
	s.joyCodeOAuthHandler.SetAuthSuccessCallback(func(stateID string) {
		management.CompleteOAuthSession(stateID)
		management.CompleteOAuthSessionsByProvider("joycode")
	})
	log.Info("JoyCode OAuth Web routes registered at /v0/oauth/joycode/*")

	if optionState.keepAliveEnabled {
		s.enableKeepAlive(optionState.keepAliveTimeout, optionState.keepAliveOnTimeout)
	}

	// Create HTTP server
	s.server = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:           wrapUnconsumedRequestBodyHandler(engine),
		ReadHeaderTimeout: muxSniffDeadline,
	}

	return s
}

// getConfig returns the current server configuration under the read lock so
// request-time readers never race with configuration reloads.
func (s *Server) getConfig() *config.Config {
	if s == nil {
		return nil
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

// Handler returns the HTTP handler used by the server.
func (s *Server) Handler() http.Handler {
	if s == nil || s.server == nil {
		return nil
	}
	return s.server.Handler
}

func (s *Server) homeHeartbeatMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := s.getConfig()
		if s == nil || cfg == nil || !cfg.Home.Enabled {
			c.Next()
			return
		}
		if c != nil && c.Request != nil {
			path := c.Request.URL.Path
			if strings.HasPrefix(path, "/v0/management/") || path == "/v0/management" || path == "/management.html" {
				c.Next()
				return
			}
		}
		client := home.Current()
		if client == nil || !client.HeartbeatOK() {
			closeUnconsumedRequestOnAbort(c)
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		c.Next()
	}
}

// setupRoutes configures the API routes for the server.
// It defines the endpoints and associates them with their respective handlers.
func (s *Server) setupRoutes() {
	healthzHandler := func(c *gin.Context) {
		if c.Request.Method == http.MethodHead {
			c.Status(http.StatusOK)
			return
		}

		c.JSON(http.StatusOK, gin.H{"status": "ok", "qoder": executor.QoderHealthSnapshot()})
	}
	s.engine.GET("/healthz", healthzHandler)
	s.engine.HEAD("/healthz", healthzHandler)

	s.engine.GET("/management.html", s.serveManagementControlPanel)

	openaiHandlers := openai.NewOpenAIAPIHandler(s.handlers)
	geminiHandlers := gemini.NewGeminiAPIHandler(s.handlers)
	geminiCLIHandlers := gemini.NewGeminiCLIAPIHandler(s.handlers)
	claudeCodeHandlers := claude.NewClaudeCodeAPIHandler(s.handlers)
	openaiResponsesHandlers := openai.NewOpenAIResponsesAPIHandler(s.handlers)

	// OpenAI compatible API routes
	v1 := s.engine.Group("/v1")
	v1.Use(AuthMiddleware(s.accessManager))
	v1.Use(s.modelWhitelistMiddleware())

	// Register /v1/models with dual authentication (apikey or management key)
	s.engine.GET("/v1/models", s.modelsAuthMiddleware(), s.unifiedModelsHandler(openaiHandlers, claudeCodeHandlers))

	v1.POST("/chat/completions", openaiHandlers.ChatCompletions)
	v1.POST("/completions", openaiHandlers.Completions)
	v1.POST("/images/generations", openaiHandlers.ImagesGenerations)
	v1.POST("/images/edits", openaiHandlers.ImagesEdits)
	v1.POST("/videos", openaiHandlers.VideosCreate)
	v1.POST("/videos/generations", openaiHandlers.XAIVideosGenerations)
	v1.POST("/videos/edits", openaiHandlers.XAIVideosEdits)
	v1.POST("/videos/extensions", openaiHandlers.XAIVideosExtensions)
	v1.GET("/videos/:request_id", openaiHandlers.XAIVideosRetrieve)
	v1.POST("/audio/speech", openaiHandlers.AudioSpeech)
	v1.POST("/tts", openaiHandlers.XAITTS)
	v1.POST("/messages", claudeCodeHandlers.ClaudeMessages)
	v1.POST("/messages/count_tokens", claudeCodeHandlers.ClaudeCountTokens)
	v1.GET("/responses", openaiResponsesHandlers.ResponsesWebsocket)
	v1.POST("/responses", openaiResponsesHandlers.Responses)
	v1.POST("/responses/compact", openaiResponsesHandlers.Compact)
	v1.POST("/alpha/search", s.codexAlphaSearch)

	// Codex CLI direct route aliases (chatgpt_base_url compatible)
	codexDirect := s.engine.Group("/backend-api/codex")
	codexDirect.Use(AuthMiddleware(s.accessManager))
	{
		codexDirect.GET("/responses", openaiResponsesHandlers.ResponsesWebsocket)
		codexDirect.POST("/responses", openaiResponsesHandlers.Responses)
		codexDirect.POST("/responses/compact", openaiResponsesHandlers.Compact)
		codexDirect.POST("/alpha/search", s.codexAlphaSearch)
	}

	// Gemini compatible API routes
	v1beta := s.engine.Group("/v1beta")
	v1beta.Use(AuthMiddleware(s.accessManager))
	{
		v1beta.GET("/models", s.geminiModelsHandler(geminiHandlers))
		v1beta.POST("/models/*action", geminiHandlers.GeminiHandler)
		v1beta.GET("/models/*action", s.geminiGetHandler(geminiHandlers))
	}

	// Root endpoint
	s.engine.GET("/", func(c *gin.Context) {
		// JoyCode login redirects to http://127.0.0.1:{port}/?authKey=...&pt_key=...
		if s.joyCodeOAuthHandler != nil {
			ptKey := c.Query("pt_key")
			if ptKey == "" {
				ptKey = c.Query("ptKey")
			}
			if ptKey != "" || c.Query("authKey") != "" {
				s.joyCodeOAuthHandler.HandleCallback(c)
				return
			}
		}

		c.JSON(http.StatusOK, gin.H{
			"status":  "ok",
			"message": "Service is running",
		})
	})

	// Event logging endpoint - handles Claude Code telemetry requests
	// Returns 200 OK to prevent 404 errors in logs
	s.engine.POST("/api/event_logging/batch", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	s.engine.POST("/v1internal:method", geminiCLIHandlers.CLIHandler)

	// OAuth callback endpoints (reuse main server port)
	// These endpoints receive provider redirects and persist
	// the short-lived code/state for the waiting goroutine.
	s.engine.GET("/anthropic/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSession(s.getConfig().AuthDir, "anthropic", state, code, errStr)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/codex/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSession(s.getConfig().AuthDir, "codex", state, code, errStr)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/gitlab/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSession(s.getConfig().AuthDir, "gitlab", state, code, errStr)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/google/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSession(s.getConfig().AuthDir, "gemini", state, code, errStr)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/antigravity/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSession(s.getConfig().AuthDir, "antigravity", state, code, errStr)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/kiro/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		authField := c.Query("auth")
		if state != "" {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSessionWithAuth(s.getConfig().AuthDir, "kiro", state, code, errStr, authField)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/xai/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSession(s.getConfig().AuthDir, "xai", state, code, errStr)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/commandcode/callback", func(c *gin.Context) {
		apiKey := c.Query("apiKey")
		if apiKey == "" {
			apiKey = c.Query("api_key")
		}
		if apiKey == "" {
			apiKey = c.Query("token")
		}
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSessionWithAuth(s.getConfig().AuthDir, "commandcode", state, apiKey, errStr, apiKey)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.POST("/commandcode/callback", func(c *gin.Context) {
		var payload struct {
			APIKey string `json:"apiKey"`
			Key    string `json:"api_key"`
			Token  string `json:"token"`
			State  string `json:"state"`
			Error  string `json:"error"`
		}
		if err := c.ShouldBindJSON(&payload); err == nil {
			apiKey := payload.APIKey
			if apiKey == "" {
				apiKey = payload.Key
			}
			if apiKey == "" {
				apiKey = payload.Token
			}
			if payload.State != "" {
				_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSessionWithAuth(s.getConfig().AuthDir, "commandcode", payload.State, apiKey, payload.Error, apiKey)
			}
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/forward", func(c *gin.Context) {
		rawURL := c.Query("url")
		rawURL, _ = url.QueryUnescape(rawURL)
		prefix := "qoder://aicoding.aicoding-agent/login-success?"
		if strings.HasPrefix(rawURL, prefix) {
			qs := rawURL[len(prefix):]
			parsed, errParse := url.ParseQuery(qs)
			if errParse == nil {
				state := parsed.Get("state")
				token := parsed.Get("tokenString")
				if token == "" {
					token = parsed.Get("token")
				}
				authField := parsed.Get("auth")
				errStr := parsed.Get("error")
				if state != "" && (token != "" || errStr != "") {
					_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSessionWithAuth(s.getConfig().AuthDir, "qoder", state, token, errStr, authField)
				}
			}
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/qoder/callback", func(c *gin.Context) {
		state := c.Query("state")
		token := c.Query("tokenString")
		if token == "" {
			token = c.Query("token")
		}
		authField := c.Query("auth")
		errStr := c.Query("error")
		if state != "" && (token != "" || errStr != "") {
			_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSessionWithAuth(s.getConfig().AuthDir, "qoder", state, token, errStr, authField)
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	devinCallbackHandler := func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		code := strings.TrimSpace(c.Query("code"))
		state := strings.TrimSpace(c.Query("state"))
		errStr := strings.TrimSpace(c.Query("error"))
		if errStr == "" {
			errStr = strings.TrimSpace(c.Query("error_description"))
		}
		if code == "" && errStr == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "code or error is required"})
			return
		}
		if _, errWrite := managementHandlers.WriteOAuthCallbackFileForPendingSession(s.getConfig().AuthDir, "devin", state, code, errStr); errWrite != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or expired OAuth callback"})
			return
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	}

	s.engine.GET("/callback", devinCallbackHandler)
	s.engine.GET("/devin/callback", devinCallbackHandler)

	// Management routes are registered lazily by registerManagementRoutes when a secret is configured.
}

func sanitizeCodexAlphaSearchBody(body []byte) []byte {
	var payload map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil || payload == nil {
		return body
	}

	removed := false
	for _, field := range []string{"prompt_cache_key", "prompt_cache_retention"} {
		if _, exists := payload[field]; exists {
			delete(payload, field)
			removed = true
		}
	}
	if !removed {
		return body
	}

	sanitizedBody, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return body
	}
	return sanitizedBody
}

// codexAlphaSearch forwards the standalone search payload without protocol translation.
func (s *Server) codexAlphaSearch(c *gin.Context) {
	if s == nil || s.handlers == nil || s.handlers.AuthManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Codex auth manager unavailable"})
		return
	}

	body, errRead := io.ReadAll(io.LimitReader(c.Request.Body, 16<<20))
	if errRead != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read search request"})
		return
	}

	var routing struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &routing)
	upstreamRequestBody := sanitizeCodexAlphaSearchBody(body)

	selectionHeaders := c.Request.Header.Clone()
	if sessionID := strings.TrimSpace(routing.ID); sessionID != "" {
		selectionHeaders.Set("X-Session-ID", sessionID)
	}
	ctx := context.WithValue(c.Request.Context(), "gin", c)
	selected, errSelect := s.handlers.AuthManager.SelectAuthByKind(ctx, "codex", strings.TrimSpace(routing.Model), auth.AuthKindOAuth, coreexecutor.Options{
		Headers:         selectionHeaders,
		OriginalRequest: body,
	})
	if errSelect != nil {
		status := http.StatusServiceUnavailable
		if statusError, ok := errSelect.(interface{ StatusCode() int }); ok && statusError.StatusCode() > 0 {
			status = statusError.StatusCode()
		}
		c.JSON(status, gin.H{"error": errSelect.Error()})
		return
	}
	logging.SetGinCPATraceID(c, selected.EnsureIndex())

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json")
	headers.Set("Originator", "codex_cli_rs")
	for _, name := range []string{"Version", "User-Agent", "Session_id", "X-Client-Request-Id"} {
		if value := strings.TrimSpace(c.GetHeader(name)); value != "" {
			headers.Set(name, value)
		}
	}
	if accountID, ok := selected.Metadata["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
		headers.Set("Chatgpt-Account-Id", accountID)
	}

	const upstreamURL = "https://chatgpt.com/backend-api/codex/alpha/search"
	req, errRequest := s.handlers.AuthManager.NewHTTPRequest(ctx, selected, http.MethodPost, upstreamURL, upstreamRequestBody, headers)
	if errRequest != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": errRequest.Error()})
		return
	}

	var authID, authLabel, authType, authValue string
	if selected != nil {
		authID = selected.ID
		authLabel = selected.Label
		authType, authValue = selected.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, s.getConfig(), helps.UpstreamRequestLog{
		URL:       upstreamURL,
		Method:    http.MethodPost,
		Headers:   req.Header.Clone(),
		Body:      upstreamRequestBody,
		Provider:  "codex",
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	resp, errHTTP := s.handlers.AuthManager.HttpRequest(ctx, selected, req)
	if errHTTP != nil {
		helps.RecordAPIResponseError(ctx, s.getConfig(), errHTTP)
		c.JSON(http.StatusBadGateway, gin.H{"error": errHTTP.Error()})
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("codex alpha search: close response body error: %v", errClose)
		}
	}()

	helps.RecordAPIResponseMetadata(ctx, s.getConfig(), resp.StatusCode, resp.Header.Clone())
	upstreamBody, errReadResponse := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if errReadResponse != nil {
		helps.RecordAPIResponseError(ctx, s.getConfig(), errReadResponse)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Failed to read Codex search response"})
		return
	}
	helps.AppendAPIResponseChunk(ctx, s.getConfig(), upstreamBody)
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		c.Header("Content-Type", contentType)
	}
	c.Status(resp.StatusCode)
	if _, errWrite := c.Writer.Write(upstreamBody); errWrite != nil {
		log.Errorf("codex alpha search: write response error: %v", errWrite)
	}
}

// AttachWebsocketRoute registers a websocket upgrade handler on the primary Gin engine.
// The handler is served as-is without additional middleware beyond the standard stack already configured.
func (s *Server) AttachWebsocketRoute(path string, handler http.Handler) {
	if s == nil || s.engine == nil || handler == nil {
		return
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		trimmed = "/v1/ws"
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	s.wsRouteMu.Lock()
	if _, exists := s.wsRoutes[trimmed]; exists {
		s.wsRouteMu.Unlock()
		return
	}
	s.wsRoutes[trimmed] = struct{}{}
	s.wsRouteMu.Unlock()

	authMiddleware := AuthMiddleware(s.accessManager)
	conditionalAuth := func(c *gin.Context) {
		if !s.wsAuthEnabled.Load() {
			middleware.CaptureAuthenticatedRequestBody(c)
			if c.IsAborted() {
				return
			}
			c.Next()
			return
		}
		authMiddleware(c)
	}
	finalHandler := func(c *gin.Context) {
		handler.ServeHTTP(c.Writer, c.Request)
		c.Abort()
	}

	s.engine.GET(trimmed, conditionalAuth, finalHandler)
}

// localOrManagementAuthMiddleware keeps local OAuth setup available while requiring
// the configured management access policy for non-loopback clients. It uses the shared
// guard.RequestClientIP to avoid duplicating IP parsing logic.
func (s *Server) localOrManagementAuthMiddleware() gin.HandlerFunc {
	managementMiddleware := s.mgmt.Middleware()
	return func(c *gin.Context) {
		if guard.RequestClientIP(c.Request) != "" {
			managementMiddleware(c)
			return
		}
		c.Next()
	}
}

func (s *Server) registerManagementRoutes() {
	if s == nil || s.engine == nil || s.mgmt == nil {
		return
	}
	if !s.managementRoutesRegistered.CompareAndSwap(false, true) {
		return
	}

	log.Info("management routes registered after secret key configuration")

	mgmt := s.engine.Group("/v0/management")
	// CORS for management is handled by engine-level s.corsMiddleware() (incl. OPTIONS preflight).
	mgmt.Use(s.managementAvailabilityMiddleware(), s.mgmt.Middleware())
	secretExport := s.mgmt.SecretExportMiddleware()
	{
		mgmt.GET("/usage", s.mgmt.GetUsageStatistics)
		// Read-only observability: counts only, no request bodies or credentials.
		mgmt.GET("/observability/requests/in-flight", s.mgmt.GetInFlightRequests)
		mgmt.GET("/usage/export", s.mgmt.ExportUsageStatistics)
		mgmt.POST("/usage/import", s.mgmt.ImportUsageStatistics)
		mgmt.GET("/usage/db", s.mgmt.GetDBUsageStatistics)
		mgmt.GET("/usage/db/overview", s.mgmt.GetDBUsageOverview)
		mgmt.GET("/usage/db/events", s.mgmt.GetDBUsageEvents)
		mgmt.GET("/usage/db/events/history", s.mgmt.GetDBUsageEventHistory)
		mgmt.GET("/usage/db/analysis", s.mgmt.GetDBUsageAnalysis)
		mgmt.GET("/usage/db/filter-options", s.mgmt.GetDBUsageEventFilterOptions)
		mgmt.GET("/pricing", s.mgmt.ListPricing)
		mgmt.PUT("/pricing", s.mgmt.UpdatePricing)
		mgmt.DELETE("/pricing", s.mgmt.DeletePricing)
		mgmt.GET("/config", secretExport, s.mgmt.GetConfig)
		mgmt.GET("/config.yaml", secretExport, s.mgmt.GetConfigYAML)
		mgmt.PUT("/config.yaml", secretExport, s.mgmt.PutConfigYAML)
		mgmt.GET("/latest-version", s.mgmt.GetLatestVersion)

		mgmt.GET("/debug", s.mgmt.GetDebug)
		mgmt.PUT("/debug", s.mgmt.PutDebug)
		mgmt.PATCH("/debug", s.mgmt.PutDebug)

		mgmt.GET("/logging-to-file", s.mgmt.GetLoggingToFile)
		mgmt.PUT("/logging-to-file", s.mgmt.PutLoggingToFile)
		mgmt.PATCH("/logging-to-file", s.mgmt.PutLoggingToFile)

		mgmt.GET("/logs-max-total-size-mb", s.mgmt.GetLogsMaxTotalSizeMB)
		mgmt.PUT("/logs-max-total-size-mb", s.mgmt.PutLogsMaxTotalSizeMB)
		mgmt.PATCH("/logs-max-total-size-mb", s.mgmt.PutLogsMaxTotalSizeMB)

		mgmt.GET("/error-logs-max-files", s.mgmt.GetErrorLogsMaxFiles)
		mgmt.PUT("/error-logs-max-files", s.mgmt.PutErrorLogsMaxFiles)
		mgmt.PATCH("/error-logs-max-files", s.mgmt.PutErrorLogsMaxFiles)

		mgmt.GET("/usage-statistics-enabled", s.mgmt.GetUsageStatisticsEnabled)
		mgmt.PUT("/usage-statistics-enabled", s.mgmt.PutUsageStatisticsEnabled)
		mgmt.PATCH("/usage-statistics-enabled", s.mgmt.PutUsageStatisticsEnabled)

		mgmt.GET("/proxy-url", secretExport, s.mgmt.GetProxyURL)
		mgmt.PUT("/proxy-url", s.mgmt.PutProxyURL)
		mgmt.PATCH("/proxy-url", s.mgmt.PutProxyURL)
		mgmt.DELETE("/proxy-url", s.mgmt.DeleteProxyURL)

		mgmt.GET("/auto-model-disabled", s.mgmt.GetDisabledAutoModels)
		mgmt.PUT("/auto-model-disabled", s.mgmt.PutDisabledAutoModels)
		mgmt.DELETE("/auto-model-disabled/:modelKey", s.mgmt.DeleteDisabledAutoModel)

		mgmt.GET("/model-selection-counts", s.mgmt.GetModelSelectionCounts)

		mgmt.GET("/auth-guard", s.mgmt.GetAuthGuardStatus)

		mgmt.POST("/api-call", s.mgmt.APICall)

		mgmt.GET("/quota-exceeded/switch-project", s.mgmt.GetSwitchProject)
		mgmt.PUT("/quota-exceeded/switch-project", s.mgmt.PutSwitchProject)
		mgmt.PATCH("/quota-exceeded/switch-project", s.mgmt.PutSwitchProject)

		mgmt.GET("/quota-exceeded/switch-preview-model", s.mgmt.GetSwitchPreviewModel)
		mgmt.PUT("/quota-exceeded/switch-preview-model", s.mgmt.PutSwitchPreviewModel)
		mgmt.PATCH("/quota-exceeded/switch-preview-model", s.mgmt.PutSwitchPreviewModel)

		mgmt.GET("/copilot-quota", s.mgmt.GetCopilotQuota)
		mgmt.GET("/kiro-quota", s.mgmt.GetKiroQuota)
		mgmt.GET("/lobsterai-quota", s.mgmt.GetLobsterAIQuota)
		mgmt.GET("/lobsterai-checkin", s.mgmt.GetLobsterAICheckin)
		mgmt.POST("/lobsterai-checkin", s.mgmt.PostLobsterAICheckin)
		mgmt.GET("/lobsterai-auto-checkin", s.mgmt.GetLobsterAIAutoCheckin)
		mgmt.PUT("/lobsterai-auto-checkin", s.mgmt.PutLobsterAIAutoCheckin)
		mgmt.PATCH("/lobsterai-auto-checkin", s.mgmt.PutLobsterAIAutoCheckin)
		mgmt.GET("/qwenwork-quota", s.mgmt.GetQwenworkQuota)
		s.mgmt.StartKiroQuotaRefresher()

		mgmt.GET("/api-keys", secretExport, s.mgmt.GetAPIKeys)
		mgmt.PUT("/api-keys", s.mgmt.PutAPIKeys)
		mgmt.PATCH("/api-keys", s.mgmt.PatchAPIKeys)
		mgmt.DELETE("/api-keys", s.mgmt.DeleteAPIKeys)
		mgmt.PATCH("/api-keys/models", s.mgmt.PatchAPIKeyModels)
		mgmt.GET("/api-key-usage", s.mgmt.GetAPIKeyUsage)
		mgmt.GET("/usage-queue", s.mgmt.GetUsageQueue)

		mgmt.GET("/gemini-api-key", secretExport, s.mgmt.GetGeminiKeys)
		mgmt.PUT("/gemini-api-key", s.mgmt.PutGeminiKeys)
		mgmt.PATCH("/gemini-api-key", s.mgmt.PatchGeminiKey)
		mgmt.DELETE("/gemini-api-key", s.mgmt.DeleteGeminiKey)

		mgmt.GET("/logs", s.mgmt.GetLogs)
		mgmt.DELETE("/logs", s.mgmt.DeleteLogs)
		mgmt.GET("/request-error-logs", s.mgmt.GetRequestErrorLogs)
		mgmt.GET("/request-error-logs/:name", s.mgmt.DownloadRequestErrorLog)
		mgmt.GET("/request-log-by-id/:id", s.mgmt.GetRequestLogByID)
		mgmt.GET("/request-log", s.mgmt.GetRequestLog)
		mgmt.PUT("/request-log", s.mgmt.PutRequestLog)
		mgmt.PATCH("/request-log", s.mgmt.PutRequestLog)
		mgmt.GET("/ws-auth", s.mgmt.GetWebsocketAuth)
		mgmt.PUT("/ws-auth", s.mgmt.PutWebsocketAuth)
		mgmt.PATCH("/ws-auth", s.mgmt.PutWebsocketAuth)

		mgmt.GET("/ampcode", secretExport, s.mgmt.GetAmpCode)
		mgmt.GET("/ampcode/upstream-url", secretExport, s.mgmt.GetAmpUpstreamURL)
		mgmt.PUT("/ampcode/upstream-url", s.mgmt.PutAmpUpstreamURL)
		mgmt.PATCH("/ampcode/upstream-url", s.mgmt.PutAmpUpstreamURL)
		mgmt.DELETE("/ampcode/upstream-url", s.mgmt.DeleteAmpUpstreamURL)
		mgmt.GET("/ampcode/upstream-api-key", secretExport, s.mgmt.GetAmpUpstreamAPIKey)
		mgmt.PUT("/ampcode/upstream-api-key", s.mgmt.PutAmpUpstreamAPIKey)
		mgmt.PATCH("/ampcode/upstream-api-key", s.mgmt.PutAmpUpstreamAPIKey)
		mgmt.DELETE("/ampcode/upstream-api-key", s.mgmt.DeleteAmpUpstreamAPIKey)
		mgmt.GET("/ampcode/restrict-management-to-localhost", s.mgmt.GetAmpRestrictManagementToLocalhost)
		mgmt.PUT("/ampcode/restrict-management-to-localhost", s.mgmt.PutAmpRestrictManagementToLocalhost)
		mgmt.PATCH("/ampcode/restrict-management-to-localhost", s.mgmt.PutAmpRestrictManagementToLocalhost)
		mgmt.GET("/ampcode/model-mappings", s.mgmt.GetAmpModelMappings)
		mgmt.PUT("/ampcode/model-mappings", s.mgmt.PutAmpModelMappings)
		mgmt.PATCH("/ampcode/model-mappings", s.mgmt.PatchAmpModelMappings)
		mgmt.DELETE("/ampcode/model-mappings", s.mgmt.DeleteAmpModelMappings)
		mgmt.GET("/ampcode/force-model-mappings", s.mgmt.GetAmpForceModelMappings)
		mgmt.PUT("/ampcode/force-model-mappings", s.mgmt.PutAmpForceModelMappings)
		mgmt.PATCH("/ampcode/force-model-mappings", s.mgmt.PutAmpForceModelMappings)
		mgmt.GET("/ampcode/upstream-api-keys", secretExport, s.mgmt.GetAmpUpstreamAPIKeys)
		mgmt.PUT("/ampcode/upstream-api-keys", s.mgmt.PutAmpUpstreamAPIKeys)
		mgmt.PATCH("/ampcode/upstream-api-keys", s.mgmt.PatchAmpUpstreamAPIKeys)
		mgmt.DELETE("/ampcode/upstream-api-keys", s.mgmt.DeleteAmpUpstreamAPIKeys)

		mgmt.GET("/request-retry", s.mgmt.GetRequestRetry)
		mgmt.PUT("/request-retry", s.mgmt.PutRequestRetry)
		mgmt.PATCH("/request-retry", s.mgmt.PutRequestRetry)
		mgmt.GET("/max-retry-interval", s.mgmt.GetMaxRetryInterval)
		mgmt.PUT("/max-retry-interval", s.mgmt.PutMaxRetryInterval)
		mgmt.PATCH("/max-retry-interval", s.mgmt.PutMaxRetryInterval)

		mgmt.GET("/force-model-prefix", s.mgmt.GetForceModelPrefix)
		mgmt.PUT("/force-model-prefix", s.mgmt.PutForceModelPrefix)
		mgmt.PATCH("/force-model-prefix", s.mgmt.PutForceModelPrefix)

		mgmt.GET("/routing/strategy", s.mgmt.GetRoutingStrategy)
		mgmt.PUT("/routing/strategy", s.mgmt.PutRoutingStrategy)
		mgmt.PATCH("/routing/strategy", s.mgmt.PutRoutingStrategy)

		mgmt.GET("/claude-api-key", secretExport, s.mgmt.GetClaudeKeys)
		mgmt.PUT("/claude-api-key", s.mgmt.PutClaudeKeys)
		mgmt.PATCH("/claude-api-key", s.mgmt.PatchClaudeKey)
		mgmt.DELETE("/claude-api-key", s.mgmt.DeleteClaudeKey)

		mgmt.GET("/codex-api-key", secretExport, s.mgmt.GetCodexKeys)
		mgmt.PUT("/codex-api-key", s.mgmt.PutCodexKeys)
		mgmt.PATCH("/codex-api-key", s.mgmt.PatchCodexKey)
		mgmt.DELETE("/codex-api-key", s.mgmt.DeleteCodexKey)

		mgmt.GET("/openai-compatibility", secretExport, s.mgmt.GetOpenAICompat)
		mgmt.PUT("/openai-compatibility", s.mgmt.PutOpenAICompat)
		mgmt.PATCH("/openai-compatibility", s.mgmt.PatchOpenAICompat)
		mgmt.DELETE("/openai-compatibility", s.mgmt.DeleteOpenAICompat)

		mgmt.GET("/vertex-api-key", secretExport, s.mgmt.GetVertexCompatKeys)
		mgmt.PUT("/vertex-api-key", s.mgmt.PutVertexCompatKeys)
		mgmt.PATCH("/vertex-api-key", s.mgmt.PatchVertexCompatKey)
		mgmt.DELETE("/vertex-api-key", s.mgmt.DeleteVertexCompatKey)

		mgmt.GET("/freebuff-auth-url", s.mgmt.RequestFreebuffToken)
		mgmt.GET("/alysis-auth-url", s.mgmt.RequestAlysisToken)
		mgmt.GET("/meta-auth-url", s.mgmt.RequestMetaToken)
		mgmt.GET("/qwenwork-auth-url", s.mgmt.RequestQwenworkToken)

		mgmt.GET("/oauth-excluded-models", s.mgmt.GetOAuthExcludedModels)
		mgmt.PUT("/oauth-excluded-models", s.mgmt.PutOAuthExcludedModels)
		mgmt.PATCH("/oauth-excluded-models", s.mgmt.PatchOAuthExcludedModels)
		mgmt.DELETE("/oauth-excluded-models", s.mgmt.DeleteOAuthExcludedModels)

		mgmt.GET("/oauth-model-alias", s.mgmt.GetOAuthModelAlias)
		mgmt.PUT("/oauth-model-alias", s.mgmt.PutOAuthModelAlias)
		mgmt.PATCH("/oauth-model-alias", s.mgmt.PatchOAuthModelAlias)
		mgmt.DELETE("/oauth-model-alias", s.mgmt.DeleteOAuthModelAlias)

		mgmt.GET("/oauth-settings", s.mgmt.GetOAuthSettings)
		mgmt.PUT("/oauth-settings", s.mgmt.PutOAuthSettings)
		mgmt.PATCH("/oauth-settings", s.mgmt.PatchOAuthSettings)
		mgmt.DELETE("/oauth-settings", s.mgmt.DeleteOAuthSettings)

		mgmt.GET("/auth-files", s.mgmt.ListAuthFiles)
		mgmt.GET("/auth-files/models", s.mgmt.GetAuthFileModels)
		mgmt.POST("/auth-files/test", s.mgmt.TestAuthFileModel)
		mgmt.POST("/auth-files/refresh", s.mgmt.RefreshAuthFile)
		mgmt.POST("/auth-files/refresh-all", s.mgmt.RefreshAuthFiles)
		mgmt.GET("/model-definitions/:channel", s.mgmt.GetStaticModelDefinitions)
		mgmt.GET("/auth-files/download", secretExport, s.mgmt.DownloadAuthFile)
		mgmt.GET("/auth-files/download-batch", secretExport, s.mgmt.DownloadAuthFilesBatch)
		mgmt.POST("/auth-files", s.mgmt.UploadAuthFile)
		mgmt.DELETE("/auth-files", s.mgmt.DeleteAuthFile)
		mgmt.PATCH("/auth-files/status", s.mgmt.PatchAuthFileStatus)
		mgmt.PATCH("/auth-files/fields", s.mgmt.PatchAuthFileFields)
		mgmt.POST("/vertex/import", s.mgmt.ImportVertexCredential)

		mgmt.GET("/oauth-providers", s.mgmt.GetOAuthProviders)
		mgmt.GET("/codex-inspection", s.mgmt.GetCodexInspectionSnapshot)
		mgmt.POST("/codex-inspection/run", s.mgmt.RunCodexInspection)
		mgmt.GET("/codex-inspection/settings", s.mgmt.GetCodexInspectionSnapshot)
		mgmt.PUT("/codex-inspection/settings", s.mgmt.UpdateCodexInspectionSettings)
		mgmt.POST("/codex-inspection/actions", s.mgmt.ExecuteCodexInspectionActions)

		mgmt.GET("/anthropic-auth-url", s.mgmt.RequestAnthropicToken)
		mgmt.GET("/codex-auth-url", s.mgmt.RequestCodexToken)
		mgmt.GET("/gitlab-auth-url", s.mgmt.RequestGitLabToken)
		mgmt.POST("/gitlab-auth-url", s.mgmt.RequestGitLabPATToken)
		mgmt.GET("/gemini-cli-auth-url", s.mgmt.RequestGeminiCLIToken)
		mgmt.GET("/antigravity-auth-url", s.mgmt.RequestAntigravityToken)
		mgmt.GET("/kilo-auth-url", s.mgmt.RequestKiloToken)
		mgmt.GET("/kimi-auth-url", s.mgmt.RequestKimiToken)
		mgmt.GET("/kimi-ai-auth-url", s.mgmt.RequestKimiAIToken)
		mgmt.GET("/iflow-auth-url", s.mgmt.RequestIFlowToken)
		mgmt.POST("/iflow-auth-url", s.mgmt.RequestIFlowCookieToken)
		mgmt.GET("/kiro-auth-url", s.mgmt.RequestKiroToken)
		mgmt.POST("/kiro-import-token", s.mgmt.KiroImportToken)
		mgmt.GET("/cursor-auth-url", s.mgmt.RequestCursorToken)
		mgmt.GET("/github-auth-url", s.mgmt.RequestGitHubToken)
		mgmt.GET("/qoder-auth-url", s.mgmt.RequestQoderToken)
		mgmt.POST("/qoder-auth-url", s.mgmt.RequestQoderPATToken)
		mgmt.GET("/qoder-campaigns", s.mgmt.GetQoderCampaigns)
		mgmt.POST("/qoder-checkin", s.mgmt.PostQoderCheckin)
		mgmt.GET("/qoder-auto-checkin", s.mgmt.GetQoderAutoCheckin)
		mgmt.PUT("/qoder-auto-checkin", s.mgmt.PutQoderAutoCheckin)
		mgmt.PATCH("/qoder-auto-checkin", s.mgmt.PutQoderAutoCheckin)
		mgmt.GET("/codebuddy-auth-url", s.mgmt.RequestCodeBuddyToken)
		mgmt.GET("/codebuddy-ai-auth-url", s.mgmt.RequestCodeBuddyAIToken)
		mgmt.GET("/codearts-auth-url", s.mgmt.RequestCodeArtsToken)
		mgmt.POST("/codearts-auth-url", s.mgmt.RequestCodeArtsAKSKToken)
		mgmt.GET("/bt-auth-url", s.mgmt.RequestBTToken)
		mgmt.POST("/bt-auth-url", s.mgmt.RequestBTToken)
		mgmt.GET("/joycode-auth-url", s.mgmt.GetJoyCodeAuthURL)
		mgmt.GET("/xai-auth-url", s.mgmt.RequestXAIToken)
		mgmt.GET("/commandcode-auth-url", s.mgmt.RequestCommandCodeToken)
		mgmt.POST("/commandcode-auth-url", s.mgmt.RequestCommandCodeToken)
		mgmt.GET("/devin-auth-url", s.mgmt.RequestDevinToken)
		mgmt.GET("/lobsterai-auth-url", s.mgmt.RequestLobsterAIToken)
		mgmt.POST("/oauth-callback", s.mgmt.PostOAuthCallback)
		mgmt.GET("/get-auth-status", s.mgmt.GetAuthStatus)
		mgmt.DELETE("/oauth-session", s.mgmt.DeleteOAuthSession)
	}
}

func (s *Server) managementAvailabilityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := s.getConfig()
		if s == nil || cfg == nil {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if cfg.Home.Enabled {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if !s.managementRoutesEnabled.Load() {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		c.Next()
	}
}

func (s *Server) serveManagementControlPanel(c *gin.Context) {
	cfg := s.getConfig()
	if cfg == nil || cfg.Home.Enabled || cfg.RemoteManagement.DisableControlPanel {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	// Disable caching so browsers always fetch the latest SPA bundle.
	c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")

	filePath := managementasset.FilePath(s.configFilePath)
	if strings.TrimSpace(filePath) != "" {
		if _, err := os.Stat(filePath); err == nil {
			c.File(filePath)
			return
		}
	}

	if strings.TrimSpace(filePath) != "" {
		if !managementasset.EnsureLatestManagementHTML(context.Background(), managementasset.StaticDir(s.configFilePath), cfg.ProxyURL, cfg.RemoteManagement.PanelGitHubRepository) {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		c.File(filePath)
		return
	}

	c.AbortWithStatus(http.StatusNotFound)
}

func contentTypeForName(name string) string {
	ext := strings.LastIndex(name, ".")
	if ext >= 0 {
		mimeType := mime.TypeByExtension(name[ext:])
		if mimeType != "" {
			return mimeType
		}
		if ext > 0 {
			secondExt := strings.LastIndex(name[:ext], ".")
			if secondExt >= 0 {
				mimeType := mime.TypeByExtension(name[secondExt:])
				if mimeType != "" {
					return mimeType
				}
			}
		}
	}

	return "application/octet-stream"
}

func (s *Server) enableKeepAlive(timeout time.Duration, onTimeout func()) {
	if timeout <= 0 || onTimeout == nil {
		return
	}

	s.keepAliveEnabled = true
	s.keepAliveTimeout = timeout
	s.keepAliveOnTimeout = onTimeout
	s.keepAliveHeartbeat = make(chan struct{}, 1)
	s.keepAliveStop = make(chan struct{}, 1)

	s.engine.GET("/keep-alive", s.handleKeepAlive)

	go s.watchKeepAlive()
}

func (s *Server) handleKeepAlive(c *gin.Context) {
	if s.localPassword != "" {
		provided := strings.TrimSpace(c.GetHeader("Authorization"))
		if provided != "" {
			parts := strings.SplitN(provided, " ", 2)
			if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
				provided = parts[1]
			}
		}
		if provided == "" {
			provided = strings.TrimSpace(c.GetHeader("X-Local-Password"))
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(s.localPassword)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid password"})
			return
		}
	}

	s.signalKeepAlive()
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (s *Server) signalKeepAlive() {
	if !s.keepAliveEnabled {
		return
	}
	select {
	case s.keepAliveHeartbeat <- struct{}{}:
	default:
	}
}

func (s *Server) watchKeepAlive() {
	if !s.keepAliveEnabled {
		return
	}

	timer := time.NewTimer(s.keepAliveTimeout)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
			log.Warnf("keep-alive endpoint idle for %s, shutting down", s.keepAliveTimeout)
			if s.keepAliveOnTimeout != nil {
				s.keepAliveOnTimeout()
			}
			return
		case <-s.keepAliveHeartbeat:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(s.keepAliveTimeout)
		case <-s.keepAliveStop:
			return
		}
	}
}

// unifiedModelsHandler creates a unified handler for the /v1/models endpoint
// that routes to different handlers based on the User-Agent header.
// If User-Agent starts with "claude-cli", it routes to Claude handler,
// otherwise it routes to OpenAI handler.
// Management keys return all models; apikeys return associated models.
func (s *Server) unifiedModelsHandler(openaiHandler *openai.OpenAIAPIHandler, claudeHandler *claude.ClaudeCodeAPIHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Check if authenticated with management key
		isMgmtKey, _ := c.Get("isManagementKey")

		// Determine allowed models based on authentication type
		var allowedModels []string
		if isMgmtKey != true {
			// apikey authentication - get associated models
			allowedModels = s.getAllowedModelsForKey(c)
		}
		// management key returns all models (allowedModels stays nil)

		if _, ok := c.Request.URL.Query()["client_version"]; ok {
			clientVersion := c.Query("client_version")
			cfg := s.getConfig()
			if s != nil && cfg != nil && cfg.Home.Enabled {
				s.handleHomeCodexClientModels(c, clientVersion)
				return
			}
			if allowedModels != nil {
				s.handleModelsWithFilter(c, openaiHandler, allowedModels, true)
				return
			}
			openaiHandler.OpenAIModels(c)
			return
		}

		cfg := s.getConfig()
		if s != nil && cfg != nil && cfg.Home.Enabled {
			s.handleHomeModels(c)
			return
		}

		userAgent := c.GetHeader("User-Agent")

		// Route to Claude handler if User-Agent starts with "claude-cli"
		if strings.HasPrefix(userAgent, "claude-cli") {
			if allowedModels != nil {
				s.handleModelsWithFilter(c, claudeHandler, allowedModels, false)
				return
			}
			claudeHandler.ClaudeModels(c)
		} else {
			if allowedModels != nil {
				s.handleModelsWithFilter(c, openaiHandler, allowedModels, true)
				return
			}
			openaiHandler.OpenAIModels(c)
		}
	}
}

// getAllowedModelsForKey returns the models whitelist for the authenticated API key,
// or nil if no whitelist is configured (all models allowed).
func (s *Server) getAllowedModelsForKey(c *gin.Context) []string {
	if s == nil {
		return nil
	}
	cfg := s.getConfig()
	if cfg == nil {
		return nil
	}
	// Get the authenticated API key from context (set by AuthMiddleware)
	apiKey, exists := c.Get("userApiKey")
	if !exists {
		return nil
	}
	keyStr, ok := apiKey.(string)
	if !ok || keyStr == "" {
		return nil
	}
	// Look up the key in config
	entry := cfg.APIKeys.GetEntry(keyStr)
	if entry == nil || len(entry.Models) == 0 {
		return nil
	}
	return entry.Models
}

// handleModelsWithFilter returns models filtered by the allowed whitelist.
// If a model in the whitelist doesn't exist in the handler's model list,
// it will be added as a basic model entry.
func (s *Server) handleModelsWithFilter(c *gin.Context, handler interface{}, allowedModels []string, isOpenAI bool) {
	allowedSet := make(map[string]bool, len(allowedModels))
	for _, m := range allowedModels {
		allowedSet[m] = true
	}

	if isOpenAI {
		openaiHandler, ok := handler.(*openai.OpenAIAPIHandler)
		if !ok {
			return
		}
		// Get all models from handler
		allModels := openaiHandler.Models()

		// Track which allowed models we found in the handler
		foundModels := make(map[string]bool)
		filteredModels := make([]map[string]any, 0, len(allowedModels))

		// First pass: find models that exist in handler
		for _, model := range allModels {
			if modelID, ok := model["id"].(string); ok && allowedSet[modelID] {
				filteredModels = append(filteredModels, model)
				foundModels[modelID] = true
			}
		}

		// Second pass: add allowed models that don't exist in handler
		for _, modelID := range allowedModels {
			if !foundModels[modelID] {
				// Create a basic model entry for whitelisted models not in handler
				filteredModels = append(filteredModels, map[string]any{
					"id":       modelID,
					"object":   "model",
					"owned_by": "whitelist",
				})
			}
		}

		c.JSON(http.StatusOK, gin.H{
			"object": "list",
			"data":   filteredModels,
		})
	} else {
		claudeHandler, ok := handler.(*claude.ClaudeCodeAPIHandler)
		if !ok {
			return
		}
		// Get all models from handler
		allModels := claudeHandler.Models()

		// Track which allowed models we found in the handler
		foundModels := make(map[string]bool)
		filteredModels := make([]map[string]any, 0, len(allowedModels))

		// First pass: find models that exist in handler
		for _, model := range allModels {
			if modelID, ok := model["id"].(string); ok && allowedSet[modelID] {
				filteredModels = append(filteredModels, model)
				foundModels[modelID] = true
			}
		}

		// Second pass: add allowed models that don't exist in handler
		for _, modelID := range allowedModels {
			if !foundModels[modelID] {
				// Create a basic model entry for whitelisted models not in handler
				filteredModels = append(filteredModels, map[string]any{
					"id":           modelID,
					"display_name": modelID,
				})
			}
		}

		firstID := ""
		lastID := ""
		if len(filteredModels) > 0 {
			if id, ok := filteredModels[0]["id"].(string); ok {
				firstID = id
			}
			if id, ok := filteredModels[len(filteredModels)-1]["id"].(string); ok {
				lastID = id
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"data":     filteredModels,
			"has_more": false,
			"first_id": firstID,
			"last_id":  lastID,
		})
	}
}

func (s *Server) handleHomeCodexClientModels(c *gin.Context, clientVersion string) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}

	models := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		model := map[string]any{
			"id":     entry.id,
			"object": "model",
		}
		if entry.created > 0 {
			model["created"] = entry.created
		}
		if entry.ownedBy != "" {
			model["owned_by"] = entry.ownedBy
		}
		if entry.displayName != "" {
			model["display_name"] = entry.displayName
			model["description"] = entry.displayName
		}
		models = append(models, model)
	}

	payload := openai.CodexClientModelsResponseForClient(models, clientVersion)
	body, errMarshal := openai.MarshalCompact(payload)
	if errMarshal != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": errMarshal.Error()})
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

func (s *Server) geminiModelsHandler(geminiHandler *gemini.GeminiAPIHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := s.getConfig()
		if s != nil && cfg != nil && cfg.Home.Enabled {
			s.handleHomeGeminiModels(c)
			return
		}

		geminiHandler.GeminiModels(c)
	}
}

func (s *Server) geminiGetHandler(geminiHandler *gemini.GeminiAPIHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := s.getConfig()
		if s != nil && cfg != nil && cfg.Home.Enabled {
			s.handleHomeGeminiModel(c)
			return
		}

		geminiHandler.GeminiGetHandler(c)
	}
}

type homeModelEntry struct {
	id          string
	created     int64
	ownedBy     string
	displayName string
}

func (s *Server) handleHomeModels(c *gin.Context) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}

	userAgent := c.GetHeader("User-Agent")
	isClaude := strings.HasPrefix(userAgent, "claude-cli")

	if isClaude {
		out := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			model := map[string]any{
				"id":       entry.id,
				"object":   "model",
				"owned_by": entry.ownedBy,
			}
			if entry.created > 0 {
				model["created_at"] = entry.created
			}
			if entry.displayName != "" {
				model["display_name"] = entry.displayName
			}
			out = append(out, model)
		}
		firstID := ""
		lastID := ""
		if len(out) > 0 {
			if id, okID := out[0]["id"].(string); okID {
				firstID = id
			}
			if id, okID := out[len(out)-1]["id"].(string); okID {
				lastID = id
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"data":     out,
			"has_more": false,
			"first_id": firstID,
			"last_id":  lastID,
		})
		return
	}

	filtered := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		model := map[string]any{
			"id":     entry.id,
			"object": "model",
		}
		if entry.created > 0 {
			model["created"] = entry.created
		}
		if entry.ownedBy != "" {
			model["owned_by"] = entry.ownedBy
		}
		filtered = append(filtered, model)
	}
	c.JSON(http.StatusOK, gin.H{
		"object": "list",
		"data":   filtered,
	})
}

func (s *Server) handleHomeGeminiModels(c *gin.Context) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"models": formatHomeGeminiModels(entries),
	})
}

func (s *Server) handleHomeGeminiModel(c *gin.Context) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}

	action := strings.TrimPrefix(c.Param("action"), "/")
	action = strings.TrimSpace(action)
	for _, entry := range entries {
		if homeGeminiModelMatches(entry, action) {
			c.JSON(http.StatusOK, formatHomeGeminiModel(entry))
			return
		}
	}

	c.JSON(http.StatusNotFound, handlers.ErrorResponse{
		Error: handlers.ErrorDetail{
			Message: "Not Found",
			Type:    "not_found",
		},
	})
}

func (s *Server) loadHomeModelEntries(c *gin.Context) ([]homeModelEntry, bool) {
	if s == nil || c == nil || c.Request == nil {
		return nil, false
	}
	client := home.Current()
	if client == nil {
		c.JSON(http.StatusServiceUnavailable, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "home control center unavailable",
				Type:    "server_error",
			},
		})
		return nil, false
	}

	raw, errGet := client.GetModels(c.Request.Context())
	if errGet != nil {
		c.JSON(http.StatusBadGateway, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: errGet.Error(),
				Type:    "server_error",
			},
		})
		return nil, false
	}

	entries, errDecode := decodeHomeModels(raw)
	if errDecode != nil {
		c.JSON(http.StatusBadGateway, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: errDecode.Error(),
				Type:    "server_error",
			},
		})
		return nil, false
	}

	return entries, true
}

func formatHomeGeminiModels(entries []homeModelEntry) []map[string]any {
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		out = append(out, formatHomeGeminiModel(entry))
	}
	return out
}

func formatHomeGeminiModel(entry homeModelEntry) map[string]any {
	name := entry.id
	if !strings.HasPrefix(name, "models/") {
		name = "models/" + name
	}
	displayName := entry.displayName
	if displayName == "" {
		displayName = entry.id
	}
	return map[string]any{
		"name":                       name,
		"displayName":                displayName,
		"description":                displayName,
		"supportedGenerationMethods": []string{"generateContent"},
	}
}

func homeGeminiModelMatches(entry homeModelEntry, action string) bool {
	id := strings.TrimSpace(entry.id)
	if id == "" || action == "" {
		return false
	}
	normalizedAction := strings.TrimPrefix(action, "models/")
	normalizedID := strings.TrimPrefix(id, "models/")
	return action == id || action == "models/"+id || normalizedAction == normalizedID
}

func decodeHomeModels(raw []byte) ([]homeModelEntry, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("home models payload is empty")
	}

	var bySection map[string][]map[string]any
	if err := json.Unmarshal(raw, &bySection); err != nil {
		return nil, fmt.Errorf("parse home models payload: %w", err)
	}
	if bySection == nil {
		return nil, fmt.Errorf("home models payload is not an object")
	}
	// The error envelope must never be interpreted as a provider model section.
	if _, hasError := bySection["error"]; hasError {
		return nil, fmt.Errorf("home models payload contains an error envelope")
	}

	seen := make(map[string]struct{})
	out := make([]homeModelEntry, 0, 256)
	hasModelRecords := false
	for section, models := range bySection {
		if models == nil {
			return nil, fmt.Errorf("home models section %q is null", section)
		}
		hasModelRecords = hasModelRecords || len(models) > 0
		for _, model := range models {
			id, _ := model["id"].(string)
			id = strings.TrimSpace(id)
			if id == "" {
				name, _ := model["name"].(string)
				name = strings.TrimSpace(name)
				id = strings.TrimPrefix(name, "models/")
			}
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}

			created := int64(0)
			switch v := model["created"].(type) {
			case float64:
				created = int64(v)
			case int64:
				created = v
			case int:
				created = int64(v)
			case json.Number:
				if n, err := v.Int64(); err == nil {
					created = n
				}
			}

			ownedBy, _ := model["owned_by"].(string)
			ownedBy = strings.TrimSpace(ownedBy)
			displayName, _ := model["display_name"].(string)
			displayName = strings.TrimSpace(displayName)
			if displayName == "" {
				displayName, _ = model["displayName"].(string)
				displayName = strings.TrimSpace(displayName)
			}

			out = append(out, homeModelEntry{
				id:          id,
				created:     created,
				ownedBy:     ownedBy,
				displayName: displayName,
			})
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	// An empty catalog is valid when the client's access scopes have no routes.
	// Non-empty sections with no usable model IDs still indicate malformed data.
	if len(out) == 0 && hasModelRecords {
		return nil, fmt.Errorf("home models payload contains no models")
	}
	return out, nil
}

// Start begins listening for and serving HTTP or HTTPS requests.
// It's a blocking call and will only return on an unrecoverable error.
//
// Returns:
//   - error: An error if the server fails to start
func (s *Server) Start() error {
	return s.StartWithReady(nil)
}

// BindEarly creates and binds the TCP listener before the server is fully initialized.
// This is useful for PaaS deployments (e.g., Vercel) where the platform expects the port
// to be bound quickly. The pre-created listener is stored and reused by StartWithReady().
// Returns the listener address for logging purposes.
func (s *Server) BindEarly() (string, error) {
	if s == nil || s.server == nil {
		return "", fmt.Errorf("server not initialized")
	}

	addr := s.server.Addr
	listener, errListen := net.Listen("tcp", addr)
	if errListen != nil {
		return "", fmt.Errorf("early bind failed: %v", errListen)
	}

	cfg := s.getConfig()
	useTLS := cfg != nil && cfg.TLS.Enable
	if useTLS {
		certPath := strings.TrimSpace(cfg.TLS.Cert)
		keyPath := strings.TrimSpace(cfg.TLS.Key)
		if certPath == "" || keyPath == "" {
			_ = listener.Close()
			return "", fmt.Errorf("early bind failed: tls.cert or tls.key is empty")
		}
		certPair, errLoad := tls.LoadX509KeyPair(certPath, keyPath)
		if errLoad != nil {
			_ = listener.Close()
			return "", fmt.Errorf("early bind failed: %v", errLoad)
		}

		tlsConfig := &tls.Config{
			Certificates: []tls.Certificate{certPair},
			NextProtos:   []string{"h2", "http/1.1"},
		}
		s.server.TLSConfig = tlsConfig
		if errHTTP2 := http2.ConfigureServer(s.server, &http2.Server{}); errHTTP2 != nil {
			log.Warnf("failed to configure HTTP/2 during early bind: %v", errHTTP2)
		}
		listener = tls.NewListener(listener, tlsConfig)
	}

	s.listenerMu.Lock()
	s.earlyListener = listener
	s.listenerMu.Unlock()

	return addr, nil
}

// SetEarlyListener accepts a pre-bound TCP listener created externally (e.g., in main.go
// before heavy initialization). This listener will be reused by StartWithReady().
func (s *Server) SetEarlyListener(listener net.Listener) {
	if s == nil {
		return
	}
	s.listenerMu.Lock()
	s.earlyListener = listener
	s.listenerMu.Unlock()
}

// StartWithReady begins serving requests and closes ready after the listener is prepared.
func (s *Server) StartWithReady(ready chan<- struct{}) error {
	if s == nil || s.server == nil {
		return fmt.Errorf("failed to start HTTP server: server not initialized")
	}

	addr := s.server.Addr

	// Check if BindEarly() already created a listener.
	s.listenerMu.Lock()
	listener := s.earlyListener
	s.earlyListener = nil // Clear so it's not reused
	s.listenerMu.Unlock()

	if listener == nil {
		// No early listener; create one now with full TLS setup.
		var errListen error
		listener, errListen = net.Listen("tcp", addr)
		if errListen != nil {
			return fmt.Errorf("failed to start HTTP server: %v", errListen)
		}

		cfg := s.getConfig()
		useTLS := cfg != nil && cfg.TLS.Enable
		if useTLS {
			certPath := strings.TrimSpace(cfg.TLS.Cert)
			keyPath := strings.TrimSpace(cfg.TLS.Key)
			if certPath == "" || keyPath == "" {
				if errClose := listener.Close(); errClose != nil {
					log.Errorf("failed to close listener after TLS validation failure: %v", errClose)
				}
				return fmt.Errorf("failed to start HTTPS server: tls.cert or tls.key is empty")
			}
			certPair, errLoad := tls.LoadX509KeyPair(certPath, keyPath)
			if errLoad != nil {
				if errClose := listener.Close(); errClose != nil {
					log.Errorf("failed to close listener after TLS key pair load failure: %v", errClose)
				}
				return fmt.Errorf("failed to start HTTPS server: %v", errLoad)
			}

			tlsConfig := &tls.Config{
				Certificates: []tls.Certificate{certPair},
				NextProtos:   []string{"h2", "http/1.1"},
			}
			s.server.TLSConfig = tlsConfig
			if errHTTP2 := http2.ConfigureServer(s.server, &http2.Server{}); errHTTP2 != nil {
				log.Warnf("failed to configure HTTP/2: %v", errHTTP2)
			}
			listener = tls.NewListener(listener, tlsConfig)
			log.Debugf("Starting API server on %s with TLS", addr)
		} else {
			log.Debugf("Starting API server on %s", addr)
		}
	} else {
		// Early listener was already set up (TLS configured in BindEarly).
		log.Debugf("Reusing early-bound listener on %s", addr)
	}

	httpListener := newMuxListener(listener.Addr(), 1024)
	s.listenerMu.Lock()
	s.muxBaseListener = listener
	s.muxHTTPListener = httpListener
	checkinCtx, cancelCheckins := context.WithCancel(context.Background())
	if s.mgmt != nil {
		s.autoCheckinCancel = cancelCheckins
		s.mgmt.StartQoderAutoCheckin(checkinCtx)
		s.mgmt.StartLobsterAIAutoCheckin(checkinCtx)
	}
	s.listenerMu.Unlock()
	defer cancelCheckins()

	httpErrCh := make(chan error, 1)
	acceptErrCh := make(chan error, 1)

	go func() {
		httpErrCh <- s.server.Serve(httpListener)
	}()
	go func() {
		acceptErrCh <- s.acceptMuxConnections(listener, httpListener)
	}()
	if ready != nil {
		close(ready)
	}

	select {
	case errServe := <-httpErrCh:
		s.listenerMu.Lock()
		muxBase := s.muxBaseListener
		muxHTTP := s.muxHTTPListener
		s.muxBaseListener = nil
		s.muxHTTPListener = nil
		s.listenerMu.Unlock()
		if muxBase != nil {
			if errClose := muxBase.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
				log.Debugf("failed to close shared listener after HTTP serve exit: %v", errClose)
			}
		}
		if muxHTTP != nil {
			_ = muxHTTP.Close()
		}
		errAccept := <-acceptErrCh
		errServe = normalizeHTTPServeError(errServe)
		errAccept = normalizeListenerError(errAccept)
		if errServe != nil {
			return fmt.Errorf("failed to start HTTP server: %v", errServe)
		}
		if errAccept != nil {
			return fmt.Errorf("failed to start HTTP server: %v", errAccept)
		}
		return nil
	case errAccept := <-acceptErrCh:
		s.listenerMu.Lock()
		muxHTTP := s.muxHTTPListener
		muxBase := s.muxBaseListener
		s.muxHTTPListener = nil
		s.muxBaseListener = nil
		s.listenerMu.Unlock()
		if muxHTTP != nil {
			_ = muxHTTP.Close()
		}
		if muxBase != nil {
			if errClose := muxBase.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
				log.Debugf("failed to close shared listener after accept loop exit: %v", errClose)
			}
		}
		errServe := <-httpErrCh
		errServe = normalizeHTTPServeError(errServe)
		errAccept = normalizeListenerError(errAccept)
		if errAccept != nil {
			return fmt.Errorf("failed to start HTTP server: %v", errAccept)
		}
		if errServe != nil {
			return fmt.Errorf("failed to start HTTP server: %v", errServe)
		}
		return nil
	}
}

// StopAccepting closes the listeners so no new connections can enter the server.
func (s *Server) StopAccepting() error {
	if s == nil {
		return nil
	}
	s.listenerMu.Lock()
	muxHTTP := s.muxHTTPListener
	muxBase := s.muxBaseListener
	s.listenerMu.Unlock()
	var stopErr error
	if muxHTTP != nil {
		if errClose := muxHTTP.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			stopErr = errClose
		}
	}
	if muxBase != nil {
		if errClose := muxBase.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) && stopErr == nil {
			stopErr = errClose
		}
	}
	return stopErr
}

// Stop closes listeners and immediately shuts down the API server without
// waiting for active connections to drain.
//
// Parameters:
//   - ctx: Context passed for compatibility.
//
// Returns:
//   - error: An error if the server fails to stop
func (s *Server) Stop(ctx context.Context) error {
	log.Debug("Stopping API server...")

	if s.keepAliveEnabled {
		select {
		case s.keepAliveStop <- struct{}{}:
		default:
		}
	}
	if s.codexWorkerCancel != nil {
		s.codexWorkerCancel()
	}
	s.listenerMu.Lock()
	cancelCheckins := s.autoCheckinCancel
	s.autoCheckinCancel = nil
	s.listenerMu.Unlock()
	if cancelCheckins != nil {
		cancelCheckins()
		s.mgmt.WaitCheckins(ctx)
	}

	s.listenerMu.Lock()
	muxHTTP := s.muxHTTPListener
	s.muxHTTPListener = nil
	muxBase := s.muxBaseListener
	s.muxBaseListener = nil
	s.listenerMu.Unlock()

	if muxHTTP != nil {
		_ = muxHTTP.Close()
	}
	if muxBase != nil {
		if errCloseBase := muxBase.Close(); errCloseBase != nil && !errors.Is(errCloseBase, net.ErrClosed) {
			log.Debugf("failed to close shared listener: %v", errCloseBase)
		}
	}

	// Close the HTTP server. With a positive server.shutdown-timeout, drain
	// in-flight requests for up to that many seconds first; otherwise close
	// immediately without graceful draining.
	var errCloseServer error
	var drainTimedOut bool
	if s.server != nil {
		drainTimeout := 0
		if cfg := s.getConfig(); cfg != nil {
			drainTimeout = cfg.ShutdownTimeoutSeconds
		}
		if drainTimeout > 0 {
			// Bound the drain by the configured budget so shutdown can never hang
			// longer than the operator chose. A tighter caller deadline still wins.
			drainCtx, cancelDrain := context.WithTimeout(ctx, time.Duration(drainTimeout)*time.Second)
			log.Debugf("draining HTTP connections for up to %ds", drainTimeout)
			errShutdown := s.server.Shutdown(drainCtx)
			cancelDrain()
			if errShutdown != nil {
				if errors.Is(errShutdown, context.DeadlineExceeded) {
					// Drain budget exhausted; in-flight requests were truncated.
					drainTimedOut = true
					log.Warnf("HTTP server drain timeout exceeded (%ds); some connections were force-closed", drainTimeout)
				} else if errors.Is(errShutdown, context.Canceled) {
					// Caller's context was canceled; log at debug level as this is expected during shutdown.
					log.Debugf("HTTP server shutdown canceled by caller context")
				} else {
					errCloseServer = errShutdown
				}
			}
		}
		// Always force-close afterwards: this terminates anything that outlived the
		// drain budget and is a no-op when Shutdown already returned cleanly.
		// Hijacked connections (WebSocket sessions) are not tracked by the HTTP
		// server; they are released by their own managers.
		errClose := s.server.Close()
		if errClose != nil && !errors.Is(errClose, http.ErrServerClosed) && !errors.Is(errClose, net.ErrClosed) && errCloseServer == nil {
			errCloseServer = errClose
		}
	}
	if errCloseServer != nil {
		return fmt.Errorf("failed to shutdown HTTP server: %v", errCloseServer)
	}
	if drainTimedOut {
		return fmt.Errorf("HTTP server shutdown: drain timeout exceeded, some connections were force-closed")
	}

	log.Debug("API server stopped")
	return nil
}

// corsMiddleware applies CORS policy for all routes.
// Non-management APIs keep Allow-Origin: *.
// Management APIs default to no CORS; origins in remote-management.cors-allowed-origins
// are reflected so private admin UIs can use custom connection addresses.
// OPTIONS preflight is answered here at engine level so it never falls through as 404.
func (s *Server) corsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/v0/management") {
			s.applyManagementCORS(c)
			return
		}

		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "*")
		c.Header("Access-Control-Expose-Headers", corsExposedResponseHeadersJoined)

		if c.Request.Method == http.MethodOptions {
			closeUnconsumedRequestOnAbort(c)
			c.AbortWithStatus(http.StatusNoContent)
			return
		}

		c.Next()
	}
}

// applyManagementCORS writes management CORS headers and short-circuits OPTIONS.
func (s *Server) applyManagementCORS(c *gin.Context) {
	// Never inherit permissive * from other layers.
	c.Header("Access-Control-Allow-Origin", "")
	c.Header("Access-Control-Allow-Methods", "")
	c.Header("Access-Control-Allow-Headers", "")
	c.Header("Access-Control-Allow-Credentials", "")

	origin := strings.TrimSpace(c.GetHeader("Origin"))
	if origin != "" && s.isManagementCORSOriginAllowed(origin) {
		c.Header("Access-Control-Allow-Origin", origin)
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		allowHeaders := strings.TrimSpace(c.GetHeader("Access-Control-Request-Headers"))
		if allowHeaders == "" {
			allowHeaders = "Authorization, Content-Type"
		}
		c.Header("Access-Control-Allow-Headers", allowHeaders)
		c.Header("Access-Control-Max-Age", "600")
		c.Writer.Header().Add("Vary", "Origin")

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
		return
	}

	if c.Request.Method == http.MethodOptions {
		// Not on allowlist (or no Origin): reject preflight without CORS headers.
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	// Non-OPTIONS without allowlist: continue without CORS headers (same-origin panel still works).
	c.Next()
}

func (s *Server) isManagementCORSOriginAllowed(origin string) bool {
	if s == nil {
		return false
	}
	cfg := s.getConfig()
	if cfg == nil {
		return false
	}
	return originAllowedByList(origin, cfg.RemoteManagement.CorsAllowedOrigins)
}

// normalizeCORSOrigin converts a configured or request origin into scheme://host[:port].
func normalizeCORSOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + strings.ToLower(u.Host)
}

func originAllowedByList(origin string, allowed []string) bool {
	normalizedOrigin := normalizeCORSOrigin(origin)
	if normalizedOrigin == "" {
		return false
	}
	for _, entry := range allowed {
		if normalizeCORSOrigin(entry) == normalizedOrigin {
			return true
		}
	}
	return false
}

func (s *Server) applyAccessConfig(oldCfg, newCfg *config.Config) {
	if s == nil || s.accessManager == nil || newCfg == nil {
		return
	}
	guard.Configure(
		newCfg.RemoteManagement.AuthMaxFailures,
		time.Duration(newCfg.RemoteManagement.AuthBanSeconds)*time.Second,
		time.Duration(newCfg.RemoteManagement.AuthWindowSeconds)*time.Second,
		newCfg.RemoteManagement.AuthEscalationThreshold,
	)
	guard.SetBlacklist(newCfg.RemoteManagement.IPBlacklist)
	if _, err := access.ApplyAccessProviders(s.accessManager, oldCfg, newCfg); err != nil {
		return
	}
}

// UpdateClients updates the server's client list and configuration.
// This method is called when the configuration or authentication tokens change.
//
// Parameters:
//   - clients: The new slice of AI service clients
//   - cfg: The new application configuration
func (s *Server) UpdateClients(cfg *config.Config) {
	// Reconstruct old config from YAML snapshot to avoid reference sharing issues
	var oldCfg *config.Config
	if len(s.oldConfigYaml) > 0 {
		_ = yaml.Unmarshal(s.oldConfigYaml, &oldCfg)
	}

	// Update request logger enabled state if it has changed
	previousRequestLog := false
	if oldCfg != nil {
		previousRequestLog = oldCfg.RequestLog
	}
	if s.requestLogger != nil && (oldCfg == nil || previousRequestLog != cfg.RequestLog) {
		if s.loggerToggle != nil {
			s.loggerToggle(cfg.RequestLog)
		} else if toggler, ok := s.requestLogger.(interface{ SetEnabled(bool) }); ok {
			toggler.SetEnabled(cfg.RequestLog)
		}
	}

	if oldCfg == nil || oldCfg.Home.Enabled != cfg.Home.Enabled {
		if setter, ok := s.requestLogger.(interface{ SetHomeEnabled(bool) }); ok {
			setter.SetHomeEnabled(cfg.Home.Enabled)
		}
	}

	if oldCfg == nil || oldCfg.LoggingToFile != cfg.LoggingToFile || oldCfg.LogsMaxTotalSizeMB != cfg.LogsMaxTotalSizeMB {
		if err := logging.ConfigureLogOutput(cfg); err != nil {
			log.Errorf("failed to reconfigure log output: %v", err)
		}
	}

	if oldCfg == nil || oldCfg.UsageStatisticsEnabled != cfg.UsageStatisticsEnabled {
		redisqueue.SetUsageStatisticsEnabled(cfg.UsageStatisticsEnabled)
	}

	if oldCfg == nil || oldCfg.RedisUsageQueueRetentionSeconds != cfg.RedisUsageQueueRetentionSeconds {
		redisqueue.SetRetentionSeconds(cfg.RedisUsageQueueRetentionSeconds)
	}

	if s.requestLogger != nil && (oldCfg == nil || oldCfg.ErrorLogsMaxFiles != cfg.ErrorLogsMaxFiles) {
		if setter, ok := s.requestLogger.(interface{ SetErrorLogsMaxFiles(int) }); ok {
			setter.SetErrorLogsMaxFiles(cfg.ErrorLogsMaxFiles)
		}
	}

	if oldCfg == nil || oldCfg.DisableCooling != cfg.DisableCooling {
		auth.SetQuotaCooldownDisabled(cfg.DisableCooling)
	}

	if oldCfg != nil && oldCfg.DisableImageGeneration != cfg.DisableImageGeneration {
		log.Infof("disable-image-generation updated: %v -> %v", oldCfg.DisableImageGeneration, cfg.DisableImageGeneration)
	}

	applySignatureCacheConfig(oldCfg, cfg)

	if s.handlers != nil && s.handlers.AuthManager != nil {
		s.handlers.AuthManager.SetRetryConfig(cfg.RequestRetry, time.Duration(cfg.MaxRetryInterval)*time.Second, cfg.MaxRetryCredentials)
	}

	// Update log level dynamically when debug flag changes
	if oldCfg == nil || oldCfg.Debug != cfg.Debug {
		util.SetLogLevel(cfg)
	}

	prevSecretEmpty := true
	if oldCfg != nil {
		prevSecretEmpty = oldCfg.RemoteManagement.SecretKey == ""
	}
	newSecretEmpty := cfg.RemoteManagement.SecretKey == ""
	if s.envManagementSecret {
		s.registerManagementRoutes()
		if s.managementRoutesEnabled.CompareAndSwap(false, true) {
			log.Info("management routes enabled via MANAGEMENT_PASSWORD")
		} else {
			s.managementRoutesEnabled.Store(true)
		}
	} else {
		switch {
		case prevSecretEmpty && !newSecretEmpty:
			s.registerManagementRoutes()
			if s.managementRoutesEnabled.CompareAndSwap(false, true) {
				log.Info("management routes enabled after secret key update")
			} else {
				s.managementRoutesEnabled.Store(true)
			}
		case !prevSecretEmpty && newSecretEmpty:
			if s.managementRoutesEnabled.CompareAndSwap(true, false) {
				log.Info("management routes disabled after secret key removal")
			} else {
				s.managementRoutesEnabled.Store(false)
			}
		default:
			s.managementRoutesEnabled.Store(!newSecretEmpty)
		}
	}
	redisqueue.SetEnabled(s.managementRoutesEnabled.Load() || (cfg != nil && cfg.Home.Enabled))

	s.applyAccessConfig(oldCfg, cfg)
	s.cfgMu.Lock()
	s.cfg = cfg
	s.cfgMu.Unlock()
	s.wsAuthEnabled.Store(cfg.WebsocketAuth)
	if oldCfg != nil && s.wsAuthChanged != nil && oldCfg.WebsocketAuth != cfg.WebsocketAuth {
		s.wsAuthChanged(oldCfg.WebsocketAuth, cfg.WebsocketAuth)
	}
	githubauth.SetToken(cfg.GitHubToken)
	managementasset.SetCurrentConfig(cfg)
	// Save YAML snapshot for next comparison
	s.oldConfigYaml, _ = yaml.Marshal(cfg)

	s.handlers.UpdateClients(&cfg.SDKConfig)

	if s.mgmt != nil {
		s.mgmt.SetConfig(cfg)
		s.mgmt.SetAuthManager(s.handlers.AuthManager)
	}

	// Notify Amp module only when Amp config has changed.
	ampConfigChanged := oldCfg == nil || !reflect.DeepEqual(oldCfg.AmpCode, cfg.AmpCode)
	if ampConfigChanged {
		if s.ampModule != nil {
			log.Debugf("triggering amp module config update")
			if err := s.ampModule.OnConfigUpdated(cfg); err != nil {
				log.Errorf("failed to update Amp module config: %v", err)
			}
		} else {
			log.Warnf("amp module is nil, skipping config update")
		}
	}

	// Count client sources from configuration and auth store.
	authEntries := 0
	if cfg != nil && !cfg.Home.Enabled {
		tokenStore := sdkAuth.GetTokenStore()
		if dirSetter, ok := tokenStore.(interface{ SetBaseDir(string) }); ok {
			dirSetter.SetBaseDir(cfg.AuthDir)
		}
		authEntries = util.CountAuthFiles(context.Background(), tokenStore)
	}
	geminiAPIKeyCount := len(cfg.GeminiKey)
	claudeAPIKeyCount := len(cfg.ClaudeKey)
	codexAPIKeyCount := len(cfg.CodexKey)
	vertexAICompatCount := len(cfg.VertexCompatAPIKey)
	openAICompatCount := 0
	for i := range cfg.OpenAICompatibility {
		entry := cfg.OpenAICompatibility[i]
		if entry.Disabled {
			continue
		}
		openAICompatCount += len(entry.APIKeyEntries)
	}

	total := authEntries + geminiAPIKeyCount + claudeAPIKeyCount + codexAPIKeyCount + vertexAICompatCount + openAICompatCount
	fmt.Printf("server clients and configuration updated: %d clients (%d auth entries + %d Gemini API keys + %d Claude API keys + %d Codex keys + %d Vertex-compat + %d OpenAI-compat)\n",
		total,
		authEntries,
		geminiAPIKeyCount,
		claudeAPIKeyCount,
		codexAPIKeyCount,
		vertexAICompatCount,
		openAICompatCount,
	)
}

func (s *Server) SetWebsocketAuthChangeHandler(fn func(bool, bool)) {
	if s == nil {
		return
	}
	s.wsAuthChanged = fn
}

// SetOnOAuthModelAliasUpdated sets the callback that will be invoked when OAuthModelAlias is updated
func (s *Server) SetOnOAuthModelAliasUpdated(fn func()) {
	if s == nil || s.mgmt == nil {
		return
	}
	s.mgmt.SetOnOAuthModelAliasUpdated(fn)
}

// SetOnOAuthSettingsUpdated sets the callback that will be invoked when OAuthSettings is updated
func (s *Server) SetOnOAuthSettingsUpdated(fn func()) {
	if s == nil || s.mgmt == nil {
		return
	}
	s.mgmt.SetOnOAuthSettingsUpdated(fn)
}

// SetOnCodexConfigUpdated sets the callback invoked after Codex API key updates.
func (s *Server) SetOnCodexConfigUpdated(fn func() error) {
	if s == nil || s.mgmt == nil {
		return
	}
	s.mgmt.SetOnCodexConfigUpdated(fn)
}

func (s *Server) SetSDKAuthManager(manager *sdkAuth.Manager) {
	if s == nil || s.mgmt == nil {
		return
	}
	s.mgmt.SetSDKAuthManager(manager)
}

// SetUsageService sets the usage service for database-backed usage queries
func (s *Server) SetUsageService(usageService service.UsageProvider) {
	if s == nil || s.mgmt == nil {
		return
	}
	s.mgmt.SetUsageService(usageService)
}

// SetPricingService sets the pricing service for database-backed pricing queries.
func (s *Server) SetPricingService(pricingService service.PricingProvider) {
	if s == nil || s.mgmt == nil {
		return
	}
	s.mgmt.SetPricingService(pricingService)
}

func (s *Server) SetInvalidAuthSnapshot(fn func() []internalwatcher.InvalidAuthEntry) {
	if s == nil || s.mgmt == nil {
		return
	}
	s.mgmt.SetInvalidAuthSnapshot(fn)
}

type codexInspectionServiceAdapter struct {
	repo    codexinspection.SnapshotRepository
	service *codexinspection.Service
	worker  *codexinspection.Worker
}

func newCodexInspectionServiceAdapter(repo codexinspection.SnapshotRepository, service *codexinspection.Service, worker *codexinspection.Worker) *codexInspectionServiceAdapter {
	return &codexInspectionServiceAdapter{
		repo:    repo,
		service: service,
		worker:  worker,
	}
}

func (a *codexInspectionServiceAdapter) GetSnapshot() (codexinspection.LatestSnapshot, error) {
	return a.service.GetSnapshot(context.Background())
}

func (a *codexInspectionServiceAdapter) Run(ctx context.Context, req codexinspection.RunRequest) (codexinspection.LatestSnapshot, error) {
	return a.service.StartRun(ctx, req)
}

func (a *codexInspectionServiceAdapter) UpdateSettings(ctx context.Context, settings codexinspection.InspectionSettings) (codexinspection.LatestSnapshot, error) {
	snapshot, err := a.service.UpdateSettings(ctx, settings)
	if err != nil {
		return codexinspection.LatestSnapshot{}, err
	}
	if a.worker != nil {
		a.worker.Reload(snapshot.Settings, snapshot.Run.NextTriggerAtMSByProvider)
	}
	return snapshot, nil
}

func (a *codexInspectionServiceAdapter) ExecuteActions(ctx context.Context, req codexinspection.ExecuteActionsRequest) (codexinspection.ExecuteActionsResult, error) {
	return a.service.ExecuteActions(ctx, req)
}

type codexInspectionGatewayAdapter struct {
	manager *auth.Manager
}

func newCodexInspectionGatewayAdapter(manager *auth.Manager) *codexInspectionGatewayAdapter {
	return &codexInspectionGatewayAdapter{manager: manager}
}

func (g *codexInspectionGatewayAdapter) ListAuthFiles(_ context.Context, provider string) ([]codexinspection.AuthFileRecord, error) {
	if g == nil || g.manager == nil {
		return []codexinspection.AuthFileRecord{}, nil
	}

	provider = strings.TrimSpace(provider)
	auths := g.manager.List()
	records := make([]codexinspection.AuthFileRecord, 0, len(auths))
	for _, item := range auths {
		if item == nil || !strings.EqualFold(strings.TrimSpace(item.Provider), provider) {
			continue
		}
		name := strings.TrimSpace(item.FileName)
		if name == "" {
			name = item.ID
		}
		displayName := strings.TrimSpace(item.Label)
		accountType, account := item.AccountInfo()
		// Inspection probes provider account endpoints, which is only
		// meaningful for OAuth credentials. Config-synthesized API keys
		// target third-party endpoints and would fail the probe, causing
		// the scheduled inspection to auto-delete or disable them.
		if strings.EqualFold(accountType, "api_key") {
			continue
		}
		if displayName == "" {
			displayName = strings.TrimSpace(account)
		}
		if displayName == "" {
			displayName = name
		}
		if accountType != "" && account == "" {
			account = accountType
		}
		records = append(records, codexinspection.AuthFileRecord{
			AuthID:      item.ID,
			FileName:    name,
			DisplayName: displayName,
			Provider:    item.Provider,
			AuthIndex:   item.Index,
			AccountID:   account,
			Disabled:    item.Disabled,
		})
	}
	return records, nil
}

func (g *codexInspectionGatewayAdapter) SetDisabled(ctx context.Context, name string, disabled bool) error {
	target, ok := g.findAuth(name)
	if !ok {
		return fmt.Errorf("auth file not found: %s", name)
	}
	target.Disabled = disabled
	if disabled {
		target.Status = auth.StatusDisabled
		target.StatusMessage = "disabled via provider inspection"
	} else {
		target.Status = auth.StatusActive
		target.StatusMessage = ""
	}
	target.UpdatedAt = time.Now()
	_, err := g.manager.Update(ctx, target)
	return err
}

func (g *codexInspectionGatewayAdapter) DeleteFiles(ctx context.Context, names []string) error {
	for _, name := range names {
		target, ok := g.findAuth(name)
		if !ok {
			return fmt.Errorf("auth file not found: %s", name)
		}
		g.manager.Remove(ctx, target.ID)
	}
	return nil
}

func (g *codexInspectionGatewayAdapter) findAuth(name string) (*auth.Auth, bool) {
	if g == nil || g.manager == nil {
		return nil, false
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, false
	}
	if target, ok := g.manager.GetByID(name); ok {
		return target, true
	}
	for _, item := range g.manager.List() {
		if item != nil && item.FileName == name {
			return item, true
		}
	}
	return nil, false
}

// (management handlers moved to internal/api/handlers/management)

// AuthMiddleware returns a Gin middleware handler that authenticates requests
// using the configured authentication providers. A configured manager with no
// providers rejects requests by default.
// AuthMiddleware authenticates requests using the access manager.
func AuthMiddleware(manager *sdkaccess.Manager) gin.HandlerFunc {
	return func(c *gin.Context) {
		if manager == nil {
			middleware.CaptureAuthenticatedRequestBody(c)
			if c.IsAborted() {
				return
			}
			c.Next()
			return
		}

		result, err := manager.Authenticate(c.Request.Context(), c.Request)
		if err == nil {
			if result != nil {
				c.Set("userApiKey", result.Principal)
				c.Set("accessProvider", result.Provider)
				if len(result.Metadata) > 0 {
					c.Set("accessMetadata", result.Metadata)
				}
				reqCtx := coreusage.WithAPIKey(c.Request.Context(), result.Principal)
				reqCtx = coreusage.WithAccessProvider(reqCtx, result.Provider)
				reqCtx = coreusage.WithIsNativeKey(reqCtx, coreusage.IsNativeAccessProvider(result.Provider))
				c.Request = c.Request.WithContext(reqCtx)
			}
			middleware.CaptureAuthenticatedRequestBody(c)
			if c.IsAborted() {
				return
			}
			c.Next()
			return
		}

		closeUnconsumedRequestOnAbort(c)
		statusCode := err.HTTPStatusCode()
		if statusCode >= http.StatusInternalServerError {
			log.Errorf("authentication middleware error: %v", err)
		}
		c.AbortWithStatusJSON(statusCode, gin.H{"error": err.Message})
	}
}

// modelWhitelistMiddleware checks if the requested model is in the API key's whitelist.
// If the whitelist is empty, all models are allowed.
func (s *Server) modelWhitelistMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Skip for management key
		isMgmtKey, _ := c.Get("isManagementKey")
		if isMgmtKey == true {
			c.Next()
			return
		}

		// Get the authenticated API key
		apiKey, exists := c.Get("userApiKey")
		if !exists {
			c.Next()
			return
		}
		keyStr, ok := apiKey.(string)
		if !ok || keyStr == "" {
			c.Next()
			return
		}

		// Get the whitelist for this key
		allowedModels := s.getAllowedModelsForKey(c)
		if len(allowedModels) == 0 {
			// No whitelist, all models allowed
			c.Next()
			return
		}

		// Extract model from request body
		var requestedModel string
		if c.Request.Method == http.MethodPost {
			bodyBytes, err := io.ReadAll(c.Request.Body)
			if err != nil {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
				return
			}
			c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

			var reqBody struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(bodyBytes, &reqBody); err == nil {
				requestedModel = reqBody.Model
			}
		}

		if requestedModel == "" {
			c.Next()
			return
		}

		// Check if model is in whitelist
		allowedSet := make(map[string]bool)
		for _, m := range allowedModels {
			allowedSet[m] = true
		}

		if !allowedSet[requestedModel] {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": fmt.Sprintf("model '%s' is not in the whitelist for this API key", requestedModel),
			})
			return
		}

		c.Next()
	}
}

// modelsAuthMiddleware authenticates /v1/models requests with management key or apikey.
// Management key returns all models; apikey returns associated models.
func (s *Server) modelsAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Try management key first (internal use)
		if s.mgmt != nil {
			clientIP, localClient := managementRequestClientIP(c.Request)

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

			if provided != "" {
				allowed, _, _ := s.mgmt.AuthenticateManagementKey(clientIP, localClient, provided)
				if allowed {
					c.Set("isManagementKey", true)
					c.Next()
					return
				}
			}
		}

		// Try apikey (external use)
		if s.accessManager != nil {
			result, err := s.accessManager.Authenticate(c.Request.Context(), c.Request)
			if err == nil {
				if result != nil {
					c.Set("userApiKey", result.Principal)
					c.Set("accessProvider", result.Provider)
					if len(result.Metadata) > 0 {
						c.Set("accessMetadata", result.Metadata)
					}
					reqCtx := coreusage.WithAPIKey(c.Request.Context(), result.Principal)
					reqCtx = coreusage.WithAccessProvider(reqCtx, result.Provider)
					reqCtx = coreusage.WithIsNativeKey(reqCtx, coreusage.IsNativeAccessProvider(result.Provider))
					c.Request = c.Request.WithContext(reqCtx)
				}
				c.Next()
				return
			}
		}

		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
	}
}

// managementRequestClientIP extracts the peer IP from Request.RemoteAddr.
func managementRequestClientIP(r *http.Request) (clientIP string, localClient bool) {
	if r == nil {
		return "", false
	}
	return guard.ParseClientIPAndLoopback(r.RemoteAddr)
}

func configuredSignatureCacheEnabled(cfg *config.Config) bool {
	if cfg != nil && cfg.AntigravitySignatureCacheEnabled != nil {
		return *cfg.AntigravitySignatureCacheEnabled
	}
	return true
}

func applySignatureCacheConfig(oldCfg, cfg *config.Config) {
	newVal := configuredSignatureCacheEnabled(cfg)
	newStrict := configuredSignatureBypassStrict(cfg)
	if oldCfg == nil {
		cache.SetSignatureCacheEnabled(newVal)
		cache.SetSignatureBypassStrictMode(newStrict)
		return
	}

	oldVal := configuredSignatureCacheEnabled(oldCfg)
	if oldVal != newVal {
		cache.SetSignatureCacheEnabled(newVal)
	}

	oldStrict := configuredSignatureBypassStrict(oldCfg)
	if oldStrict != newStrict {
		cache.SetSignatureBypassStrictMode(newStrict)
	}
}

func configuredSignatureBypassStrict(cfg *config.Config) bool {
	if cfg != nil && cfg.AntigravitySignatureBypassStrict != nil {
		return *cfg.AntigravitySignatureBypassStrict
	}
	return false
}
