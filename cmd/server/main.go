// Package main provides the entry point for the CLI Proxy API server.
// This server acts as a proxy that provides OpenAI/Gemini/Claude compatible API interfaces
// for CLI models, allowing CLI models to be used with tools and libraries designed for standard AI APIs.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	configaccess "github.com/router-for-me/CLIProxyAPI/v7/internal/access/config_access"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/authfiles"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/cmd"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/githubauth"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/managementasset"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/store"
	_ "github.com/router-for-me/CLIProxyAPI/v7/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/tui"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage"
	usageconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/config"
	usagerepository "github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/repository"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v7/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var (
	Version           = "dev"
	Commit            = "none"
	BuildDate         = "unknown"
	CPAToken          = ""
	DefaultConfigPath = ""

	// earlyBoundListener holds a pre-bound TCP listener created before heavy initialization
	// (e.g., database migration). This allows PaaS platforms like Vercel to detect the port
	// as open within their startup timeout. The listener is consumed by the server during startup.
	earlyBoundListener net.Listener

	resolveRuntimeAuthDir = util.ResolveAuthDir

	openRuntimeSQLiteUsageDatabase = func(path string) (*gorm.DB, error) {
		return usage.InitUsageDB(usage.DBConfig{Path: path})
	}
	openRuntimePostgresUsageDatabase = func(dsn string) (*gorm.DB, error) {
		return usagerepository.OpenPostgresDatabase(usageconfig.Config{PostgresDSN: dsn})
	}
	initializeRuntimeUsageDatabase = initializeUsageDatabase
)

// pgUsagePersister adapts PostgresStore to usage.UsagePersister.
type pgUsagePersister struct {
	*store.PostgresStore
}

func (p *pgUsagePersister) LoadUsage() (*usage.StatisticsSnapshot, error) {
	return p.PostgresStore.LoadUsage(context.Background())
}

func (p *pgUsagePersister) SaveUsage(snapshot *usage.StatisticsSnapshot) error {
	return p.PostgresStore.SaveUsage(context.Background(), snapshot)
}

// objUsagePersister adapts ObjectTokenStore to usage.UsagePersister.
type objUsagePersister struct {
	*store.ObjectTokenStore
}

func (o *objUsagePersister) LoadUsage() (*usage.StatisticsSnapshot, error) {
	return o.ObjectTokenStore.LoadUsage(context.Background())
}

func (o *objUsagePersister) SaveUsage(snapshot *usage.StatisticsSnapshot) error {
	return o.ObjectTokenStore.SaveUsage(context.Background(), snapshot)
}

// gitUsagePersister adapts GitTokenStore to usage.UsagePersister.
type gitUsagePersister struct {
	*store.GitTokenStore
}

func (g *gitUsagePersister) LoadUsage() (*usage.StatisticsSnapshot, error) {
	return g.GitTokenStore.LoadUsage(context.Background())
}

func (g *gitUsagePersister) SaveUsage(snapshot *usage.StatisticsSnapshot) error {
	return g.GitTokenStore.SaveUsage(context.Background(), snapshot)
}

// init initializes the shared logger setup.
func init() {
	logging.SetupBaseLogger()
	buildinfo.Version = Version
	buildinfo.Commit = Commit
	buildinfo.BuildDate = BuildDate
	buildinfo.CPAToken = CPAToken
}

func restoreGitStoreUsageDatabase(gitStoreInst *store.GitTokenStore, usageDBPath string) error {
	if gitStoreInst == nil || strings.TrimSpace(usageDBPath) == "" {
		return nil
	}
	if err := gitStoreInst.EnsureRepository(); err != nil {
		return err
	}
	repoUsagePath := filepath.Join(gitStoreInst.AuthDir(), "usage.db")
	if filepath.Clean(repoUsagePath) == filepath.Clean(usageDBPath) {
		return nil
	}
	data, err := os.ReadFile(repoUsagePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(usageDBPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(usageDBPath, data, 0o600)
}

func restoreObjectStoreUsageDatabase(objectStoreInst *store.ObjectTokenStore, usageDBPath string) error {
	if objectStoreInst == nil || strings.TrimSpace(usageDBPath) == "" {
		return nil
	}
	repoUsagePath := filepath.Join(objectStoreInst.AuthDir(), "usage.db")
	if filepath.Clean(repoUsagePath) == filepath.Clean(usageDBPath) {
		return nil
	}
	data, err := os.ReadFile(repoUsagePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(usageDBPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(usageDBPath, data, 0o600)
}

func closeUsageSQLDB(sqlDB *sql.DB) error {
	if sqlDB == nil {
		return nil
	}
	if err := sqlDB.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		return err
	}
	return nil
}

func persistGitStoreUsageDatabase(gitStoreInst *store.GitTokenStore, usageDB *gorm.DB) error {
	if gitStoreInst == nil || usageDB == nil {
		return nil
	}
	sqlDB, err := usageDB.DB()
	if err != nil {
		return err
	}
	if err := usageDB.Exec("PRAGMA wal_checkpoint(FULL)").Error; err != nil {
		return err
	}
	if err := closeUsageSQLDB(sqlDB); err != nil {
		return err
	}
	usagePath := filepath.Join(gitStoreInst.AuthDir(), "usage.db")
	return gitStoreInst.PersistAuthFiles(context.Background(), "Update usage database", usagePath)
}

func persistObjectStoreUsageDatabase(objectStoreInst *store.ObjectTokenStore, usageDB *gorm.DB) error {
	if objectStoreInst == nil || usageDB == nil {
		return nil
	}
	sqlDB, err := usageDB.DB()
	if err != nil {
		return err
	}
	if err := usageDB.Exec("PRAGMA wal_checkpoint(FULL)").Error; err != nil {
		return err
	}
	if err := closeUsageSQLDB(sqlDB); err != nil {
		return err
	}
	usagePath := filepath.Join(objectStoreInst.AuthDir(), "usage.db")
	return objectStoreInst.PersistAuthFiles(context.Background(), "Update usage database", usagePath)
}

func initializeUsageDatabase(dataDir string, usePostgresStore bool, pgStoreDSN string, useGitStore bool, gitStoreInst *store.GitTokenStore, useObjectStore bool, objectStoreInst *store.ObjectTokenStore) (*gorm.DB, error) {
	if usePostgresStore {
		return openRuntimePostgresUsageDatabase(pgStoreDSN)
	}

	resolvedDataDir, err := util.ResolveAuthDir(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve usage data directory: %w", err)
	}
	if err := os.MkdirAll(resolvedDataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create usage data directory %s: %w", resolvedDataDir, err)
	}
	usageDBPath := filepath.Join(resolvedDataDir, "usage.db")
	if useGitStore {
		if err := restoreGitStoreUsageDatabase(gitStoreInst, usageDBPath); err != nil {
			return nil, err
		}
	}
	if useObjectStore {
		if err := restoreObjectStoreUsageDatabase(objectStoreInst, usageDBPath); err != nil {
			return nil, err
		}
	}
	return openRuntimeSQLiteUsageDatabase(usageDBPath)
}

func prepareRuntimeAuthDirAndUsageDatabase(cfg *config.Config, usePostgresStore bool, pgStoreDSN string, useGitStore bool, gitStoreInst *store.GitTokenStore, useObjectStore bool, objectStoreInst *store.ObjectTokenStore) (*gorm.DB, bool, error) {
	resolvedAuthDir, err := resolveRuntimeAuthDir(cfg.AuthDir)
	if err != nil {
		return nil, false, err
	}
	cfg.AuthDir = resolvedAuthDir
	if !cfg.UsageStatisticsEnabled {
		return nil, true, nil
	}
	usageDB, err := initializeRuntimeUsageDatabase(cfg.AuthDir, usePostgresStore, pgStoreDSN, useGitStore, gitStoreInst, useObjectStore, objectStoreInst)
	if err != nil {
		return nil, true, err
	}
	return usageDB, true, nil
}

// setKiroIncognitoMode sets the incognito browser mode for Kiro authentication.
// Kiro defaults to incognito mode for multi-account support.
// Users can explicitly override with --incognito or --no-incognito flags.
func setKiroIncognitoMode(cfg *config.Config, useIncognito, noIncognito bool) {
	if useIncognito {
		cfg.IncognitoBrowser = true
	} else if noIncognito {
		cfg.IncognitoBrowser = false
	} else {
		cfg.IncognitoBrowser = true // Kiro default
	}
}

// main is the entry point of the application.
// It parses command-line flags, loads configuration, and starts the appropriate
// service based on the provided flags (login, codex-login, or server mode).
//
// run performs the work and reports the process exit status so deferred cleanup
// runs before the process exits.
func main() {
	os.Exit(run())
}

// logStartupErrorf writes a startup failure to stderr as well as the logger so
// the message survives when file-backed logging is not configured yet.
func logStartupErrorf(format string, args ...any) {
	if log.StandardLogger().Out != os.Stderr {
		_, _ = fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
	log.Errorf(format, args...)
}

// run executes the CLI and returns the process exit status.
func run() (exitStatus int) {
	fmt.Printf("CLIProxyAPI Version: %s, Commit: %s, BuiltAt: %s\n", buildinfo.Version, buildinfo.Commit, buildinfo.BuildDate)

	// Command-line flags to control the application's behavior.
	var login bool
	var codexLogin bool
	var codexDeviceLogin bool
	var claudeLogin bool
	var kiloLogin bool
	var iflowLogin bool
	var iflowCookie bool
	var gitlabLogin bool
	var gitlabTokenLogin bool
	var noBrowser bool
	var oauthCallbackPort int
	var antigravityLogin bool
	var kimiLogin bool
	var kimiAILogin bool
	var cursorLogin bool
	var kiroLogin bool
	var kiroGoogleLogin bool
	var kiroAWSLogin bool
	var kiroAWSAuthCode bool
	var kiroImport bool
	var kiroIDCLogin bool
	var kiroIDCStartURL string
	var kiroIDCRegion string
	var kiroIDCFlow string
	var githubCopilotLogin bool
	var codeBuddyLogin bool
	var codeBuddyAILogin bool
	var btLogin bool
	var qoderLogin bool
	var codeartsLogin bool
	var codeartsAKSKLogin bool
	var joycodeLogin bool
	var xaiLogin bool
	var commandCodeLogin bool
	var devinLogin bool
	var alysisLogin bool
	var metaLogin bool
	var qwenworkLogin bool
	var projectID string
	var vertexImport string
	var vertexImportPrefix string
	var configPath string
	var password string
	var homeJWT string
	var homeDisableClusterDiscovery bool
	var tuiMode bool
	var standalone bool
	var noIncognito bool
	var useIncognito bool
	var localModel bool
	var homeClient *home.Client

	// Define command-line flags for different operation modes.
	flag.BoolVar(&login, "login", false, "Login Google Account")
	flag.BoolVar(&codexLogin, "codex-login", false, "Login to Codex using OAuth")
	flag.BoolVar(&codexDeviceLogin, "codex-device-login", false, "Login to Codex using device code flow")
	flag.BoolVar(&claudeLogin, "claude-login", false, "Login to Claude using OAuth")
	flag.BoolVar(&kiloLogin, "kilo-login", false, "Login to Kilo AI using device flow")
	flag.BoolVar(&iflowLogin, "iflow-login", false, "Login to iFlow using OAuth")
	flag.BoolVar(&iflowCookie, "iflow-cookie", false, "Login to iFlow using Cookie")
	flag.BoolVar(&gitlabLogin, "gitlab-login", false, "Login to GitLab Duo using OAuth")
	flag.BoolVar(&gitlabTokenLogin, "gitlab-token-login", false, "Login to GitLab Duo using a personal access token")
	flag.BoolVar(&noBrowser, "no-browser", false, "Don't open browser automatically for OAuth")
	flag.IntVar(&oauthCallbackPort, "oauth-callback-port", 0, "Override OAuth callback port (defaults to provider-specific port)")
	flag.BoolVar(&useIncognito, "incognito", false, "Open browser in incognito/private mode for OAuth (useful for multiple accounts)")
	flag.BoolVar(&noIncognito, "no-incognito", false, "Force disable incognito mode (uses existing browser session)")
	flag.BoolVar(&antigravityLogin, "antigravity-login", false, "Login to Antigravity using OAuth")
	flag.BoolVar(&kimiLogin, "kimi-login", false, "Login to Kimi (.com) using OAuth")
	flag.BoolVar(&kimiAILogin, "kimi-ai-login", false, "Login to Kimi.ai using OAuth")
	flag.BoolVar(&cursorLogin, "cursor-login", false, "Login to Cursor using OAuth")
	flag.BoolVar(&kiroLogin, "kiro-login", false, "Login to Kiro using Google OAuth")
	flag.BoolVar(&kiroGoogleLogin, "kiro-google-login", false, "Login to Kiro using Google OAuth (same as --kiro-login)")
	flag.BoolVar(&kiroAWSLogin, "kiro-aws-login", false, "Login to Kiro using AWS Builder ID (device code flow)")
	flag.BoolVar(&kiroAWSAuthCode, "kiro-aws-authcode", false, "Login to Kiro using AWS Builder ID (authorization code flow, better UX)")
	flag.BoolVar(&kiroImport, "kiro-import", false, "Import Kiro token from Kiro IDE (~/.aws/sso/cache/kiro-auth-token.json)")
	flag.BoolVar(&kiroIDCLogin, "kiro-idc-login", false, "Login to Kiro using IAM Identity Center (IDC)")
	flag.StringVar(&kiroIDCStartURL, "kiro-idc-start-url", "", "IDC start URL (required with --kiro-idc-login)")
	flag.StringVar(&kiroIDCRegion, "kiro-idc-region", "", "IDC region (default: us-east-1)")
	flag.StringVar(&kiroIDCFlow, "kiro-idc-flow", "", "IDC flow type: authcode (default) or device")
	flag.BoolVar(&githubCopilotLogin, "github-copilot-login", false, "Login to GitHub Copilot using device flow")
	flag.BoolVar(&codeBuddyLogin, "codebuddy-login", false, "Login to CodeBuddy using browser OAuth flow")
	flag.BoolVar(&codeBuddyAILogin, "codebuddy-ai-login", false, "Login to CodeBuddy AI (www.codebuddy.ai) using browser OAuth flow")
	flag.BoolVar(&btLogin, "bt-login", false, "Login to BaoTa Panel AI using phone and password")
	flag.BoolVar(&qoderLogin, "qoder-login", false, "Login to Qoder using PKCE browser flow")
	flag.BoolVar(&codeartsLogin, "codearts-login", false, "Login to HuaweiCloud CodeArts using OAuth")
	flag.BoolVar(&codeartsAKSKLogin, "codearts-aksk-login", false, "Login to HuaweiCloud CodeArts using permanent IAM AK/SK (CODEARTS_CLI_AK / CODEARTS_CLI_SK)")
	flag.BoolVar(&joycodeLogin, "joycode-login", false, "Login to JoyCode using OAuth")
	flag.BoolVar(&xaiLogin, "xai-login", false, "Login to xAI using OAuth")
	flag.BoolVar(&commandCodeLogin, "commandcode-login", false, "Login to Command Code using browser OAuth")
	flag.BoolVar(&devinLogin, "devin-login", false, "Login to Devin using OAuth")
	flag.BoolVar(&alysisLogin, "alysis-login", false, "Login to Alysis Code Pro using device flow")
	flag.BoolVar(&metaLogin, "meta-login", false, "Login to Meta using OAuth")
	flag.BoolVar(&qwenworkLogin, "qwenwork-login", false, "Login to QwenWork (千问办公) using OAuth device flow")
	flag.StringVar(&projectID, "project_id", "", "Project ID (Gemini only, not required)")
	flag.StringVar(&configPath, "config", DefaultConfigPath, "Configure File Path")
	flag.StringVar(&vertexImport, "vertex-import", "", "Import Vertex service account key JSON file")
	flag.StringVar(&vertexImportPrefix, "vertex-import-prefix", "", "Prefix for Vertex model namespacing (use with -vertex-import)")
	flag.StringVar(&password, "password", "", "")
	flag.StringVar(&homeJWT, "home-jwt", "", "Home control plane JWT for mTLS certificate bootstrap and connection")
	flag.BoolVar(&homeDisableClusterDiscovery, "home-disable-cluster-discovery", false, "Disable Home CLUSTER NODES discovery and keep using the configured -home-jwt address")
	flag.BoolVar(&tuiMode, "tui", false, "Start with terminal management UI")
	flag.BoolVar(&standalone, "standalone", false, "In TUI mode, start an embedded local server")
	flag.BoolVar(&localModel, "local-model", false, "Use embedded model catalogs unless models.catalog, models.codex-catalog, or models.devin-catalog explicitly overrides the source")

	flag.CommandLine.Usage = func() {
		out := flag.CommandLine.Output()
		_, _ = fmt.Fprintf(out, "Usage of %s\n", os.Args[0])
		flag.CommandLine.VisitAll(func(f *flag.Flag) {
			if f.Name == "password" {
				return
			}
			s := fmt.Sprintf("  -%s", f.Name)
			name, unquoteUsage := flag.UnquoteUsage(f)
			if name != "" {
				s += " " + name
			}
			if len(s) <= 4 {
				s += "	"
			} else {
				s += "\n    "
			}
			if unquoteUsage != "" {
				s += unquoteUsage
			}
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
				s += fmt.Sprintf(" (default %s)", f.DefValue)
			}
			_, _ = fmt.Fprint(out, s+"\n")
		})
	}

	// Parse the command-line flags.
	flag.Parse()

	// Core application variables.
	var err error
	var cfg *config.Config
	var isCloudDeploy bool
	var configLoadedFromHome bool

	// Bootstrap timeouts (used before config is loaded).
	// After config is loaded, cfg.Timeouts values are used in other modules.
	bootstrapTimeout := 30 * time.Second
	objectStoreBootstrapTimeout := 300 * time.Second
	var (
		usePostgresStore     bool
		pgStoreDSN           string
		pgStoreSchema        string
		pgStoreLocalPath     string
		pgStoreInst          *store.PostgresStore
		useGitStore          bool
		gitStoreRemoteURL    string
		gitStoreUser         string
		gitStorePassword     string
		gitStoreBranch       string
		gitStoreLocalPath    string
		gitStoreInst         *store.GitTokenStore
		gitStoreRoot         string
		useObjectStore       bool
		objectStoreEndpoint  string
		objectStoreAccess    string
		objectStoreSecret    string
		objectStoreBucket    string
		objectStoreLocalPath string
		objectStoreInst      *store.ObjectTokenStore
	)

	wd, err := os.Getwd()
	if err != nil {
		logStartupErrorf("failed to get working directory: %v", err)
		return 1
	}

	// Load environment variables from .env if present.
	if errLoad := godotenv.Load(filepath.Join(wd, ".env")); errLoad != nil {
		if !errors.Is(errLoad, os.ErrNotExist) {
			log.WithError(errLoad).Warn("failed to load .env file")
		}
	}

	lookupEnv := func(keys ...string) (string, bool) {
		for _, key := range keys {
			if value, ok := os.LookupEnv(key); ok {
				if trimmed := strings.TrimSpace(value); trimmed != "" {
					return trimmed, true
				}
			}
		}
		return "", false
	}
	writableBase := util.WritablePath()

	if strings.TrimSpace(homeJWT) == "" {
		if v, ok := lookupEnv("HOME_JWT", "home_jwt"); ok {
			homeJWT = v
		}
	}

	if value, ok := lookupEnv("PGSTORE_DSN", "pgstore_dsn"); ok {
		usePostgresStore = true
		pgStoreDSN = value
	}
	if usePostgresStore {
		if value, ok := lookupEnv("PGSTORE_SCHEMA", "pgstore_schema"); ok {
			pgStoreSchema = value
		}
		if value, ok := lookupEnv("PGSTORE_LOCAL_PATH", "pgstore_local_path"); ok {
			pgStoreLocalPath = value
		}
		if pgStoreLocalPath == "" {
			if writableBase != "" {
				pgStoreLocalPath = writableBase
			} else {
				pgStoreLocalPath = wd
			}
		}
		useGitStore = false
	}
	if value, ok := lookupEnv("GITSTORE_GIT_URL", "gitstore_git_url"); ok {
		useGitStore = true
		gitStoreRemoteURL = value
	}
	if value, ok := lookupEnv("GITSTORE_GIT_USERNAME", "gitstore_git_username"); ok {
		gitStoreUser = value
	}
	if value, ok := lookupEnv("GITSTORE_GIT_TOKEN", "gitstore_git_token"); ok {
		gitStorePassword = value
	}
	if value, ok := lookupEnv("GITSTORE_LOCAL_PATH", "gitstore_local_path"); ok {
		gitStoreLocalPath = value
	}
	if value, ok := lookupEnv("GITSTORE_GIT_BRANCH", "gitstore_git_branch"); ok {
		gitStoreBranch = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_ENDPOINT", "objectstore_endpoint"); ok {
		useObjectStore = true
		objectStoreEndpoint = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_ACCESS_KEY", "objectstore_access_key"); ok {
		objectStoreAccess = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_SECRET_KEY", "objectstore_secret_key"); ok {
		objectStoreSecret = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_BUCKET", "objectstore_bucket"); ok {
		objectStoreBucket = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_LOCAL_PATH", "objectstore_local_path"); ok {
		objectStoreLocalPath = value
	}

	// Check for cloud deploy mode only on first execution
	// Read env var name in uppercase: DEPLOY
	deployEnv := os.Getenv("DEPLOY")
	if deployEnv == "cloud" {
		isCloudDeploy = true
	}

	// Early-bind the TCP port before any heavy initialization (database migration,
	// auth loading, etc.) when EARLY_BIND is set. This satisfies PaaS startup
	// timeouts (e.g., Vercel's ~28s limit).
	// Port priority: PORT env var > config file.
	if _, earlyBindEnabled := lookupEnv("EARLY_BIND"); earlyBindEnabled {
		earlyPort := 0
		// First try PORT env var.
		if portStr, ok := lookupEnv("PORT"); ok {
			if port, err := strconv.Atoi(portStr); err == nil && port > 0 && port <= 65535 {
				earlyPort = port
			}
		}
		// Fallback to config file.
		if earlyPort == 0 {
			earlyConfigPath := configPath
			if strings.TrimSpace(earlyConfigPath) == "" {
				earlyConfigPath = filepath.Join(wd, "config.yaml")
			}
			if earlyCfg, errEarly := config.LoadConfigOptional(earlyConfigPath, false); errEarly == nil && earlyCfg != nil {
				earlyPort = earlyCfg.Port
			}
		}
		if earlyPort <= 0 || earlyPort > 65535 {
			log.Info("EARLY_BIND is set but no valid port found (PORT env or config file), skipping early bind")
		} else {
			host := ""
			if hostStr, okHost := lookupEnv("HOST"); okHost {
				host = hostStr
			}
			addr := fmt.Sprintf("%s:%d", host, earlyPort)
			if listener, errListen := net.Listen("tcp", addr); errListen != nil {
				log.Warnf("failed to early-bind port %s: %v (continuing without early bind)", addr, errListen)
			} else {
				earlyBoundListener = listener
				log.Infof("Early-bound TCP listener on %s (EARLY_BIND enabled)", addr)
			}
		}
	}

	// Determine and load the configuration file.
	// Prefer the Postgres store when configured, otherwise fallback to git or local files.
	var configFilePath string
	if strings.TrimSpace(homeJWT) != "" {
		configLoadedFromHome = true
		ctxHome, cancelHome := context.WithTimeout(context.Background(), bootstrapTimeout)
		homeCfg, errHomeCfg := home.ConfigFromJWT(ctxHome, homeJWT)
		cancelHome()
		if errHomeCfg != nil {
			logStartupErrorf("invalid -home-jwt: %v", errHomeCfg)
			return 1
		}
		if homeDisableClusterDiscovery {
			homeCfg.DisableClusterDiscovery = true
		}
		tempHomeClient := home.New(homeCfg, 0, 0)

		ctxHomeConfig, cancelHomeConfig := context.WithTimeout(context.Background(), bootstrapTimeout)
		raw, errGetConfig := tempHomeClient.GetConfig(ctxHomeConfig)
		cancelHomeConfig()
		if errGetConfig != nil {
			tempHomeClient.Close()
			logStartupErrorf("failed to fetch config from home: %v", errGetConfig)
			return 1
		}

		parsed, errParseConfig := config.ParseConfigBytes(raw)
		if errParseConfig != nil {
			tempHomeClient.Close()
			logStartupErrorf("failed to parse config payload from home: %v", errParseConfig)
			return 1
		}
		if parsed == nil {
			parsed = &config.Config{}
		}
		parsed.Home = homeCfg
		parsed.Port = 8317 // Default to 8317 for home mode
		parsed.UsageStatisticsEnabled = true
		cfg = parsed

		tempHomeClient.Close()
		homeClient = home.New(homeCfg, parsed.Timeouts.HomeRedisOperationSeconds, parsed.Timeouts.HomeSubscriptionReceiveSeconds)
		defer func() {
			if homeClient != nil {
				homeClient.Close()
			}
		}()

		// Keep a non-empty config path for downstream components (log paths, management assets, etc),
		// but do not require the file to exist when loading config from home.
		if strings.TrimSpace(configPath) != "" {
			configFilePath = configPath
		} else {
			configFilePath = filepath.Join(wd, "config.yaml")
		}

		// Local stores are intentionally disabled when config is loaded from home.
		usePostgresStore = false
		useObjectStore = false
		useGitStore = false
	} else if usePostgresStore {
		if pgStoreLocalPath == "" {
			pgStoreLocalPath = wd
		}
		pgStoreLocalPath = filepath.Join(pgStoreLocalPath, "pgstore")
		ctx, cancel := context.WithTimeout(context.Background(), bootstrapTimeout)
		pgStoreInst, err = store.NewPostgresStore(ctx, store.PostgresStoreConfig{
			DSN:      pgStoreDSN,
			Schema:   pgStoreSchema,
			SpoolDir: pgStoreLocalPath,
		})
		cancel()
		if err != nil {
			logStartupErrorf("failed to initialize postgres token store: %v", err)
			return 1
		}
		examplePath := filepath.Join(wd, "config.example.yaml")
		ctx, cancel = context.WithTimeout(context.Background(), bootstrapTimeout)
		if errBootstrap := pgStoreInst.Bootstrap(ctx, examplePath); errBootstrap != nil {
			cancel()
			logStartupErrorf("failed to bootstrap postgres-backed config: %v", errBootstrap)
			return 1
		}
		cancel()
		configFilePath = pgStoreInst.ConfigPath()
		cfg, err = config.LoadConfigOptional(configFilePath, isCloudDeploy)
		if err == nil {
			cfg.AuthDir = pgStoreInst.AuthDir()
			log.Infof("postgres-backed token store enabled, workspace path: %s", pgStoreInst.WorkDir())
		}
	} else if useObjectStore {
		if objectStoreLocalPath == "" {
			if writableBase != "" {
				objectStoreLocalPath = writableBase
			} else {
				objectStoreLocalPath = wd
			}
		}
		objectStoreRoot := filepath.Join(objectStoreLocalPath, "objectstore")
		resolvedEndpoint := strings.TrimSpace(objectStoreEndpoint)
		useSSL := true
		if strings.Contains(resolvedEndpoint, "://") {
			parsed, errParse := url.Parse(resolvedEndpoint)
			if errParse != nil {
				logStartupErrorf("failed to parse object store endpoint %q: %v", objectStoreEndpoint, errParse)
				return 1
			}
			switch strings.ToLower(parsed.Scheme) {
			case "http":
				useSSL = false
			case "https":
				useSSL = true
			default:
				logStartupErrorf("unsupported object store scheme %q (only http and https are allowed)", parsed.Scheme)
				return 1
			}
			if parsed.Host == "" {
				logStartupErrorf("object store endpoint %q is missing host information", objectStoreEndpoint)
				return 1
			}
			resolvedEndpoint = parsed.Host
			if parsed.Path != "" && parsed.Path != "/" {
				resolvedEndpoint = strings.TrimSuffix(parsed.Host+parsed.Path, "/")
			}
		}
		resolvedEndpoint = strings.TrimRight(resolvedEndpoint, "/")
		objCfg := store.ObjectStoreConfig{
			Endpoint:  resolvedEndpoint,
			Bucket:    objectStoreBucket,
			AccessKey: objectStoreAccess,
			SecretKey: objectStoreSecret,
			LocalRoot: objectStoreRoot,
			UseSSL:    useSSL,
			PathStyle: true,
		}
		objectStoreInst, err = store.NewObjectTokenStore(objCfg)
		if err != nil {
			logStartupErrorf("failed to initialize object token store: %v", err)
			return 1
		}
		examplePath := filepath.Join(wd, "config.example.yaml")
		log.Infof("Starting object store bootstrap (timeout: 5 minutes)...")
		ctx, cancel := context.WithTimeout(context.Background(), objectStoreBootstrapTimeout)
		if errBootstrap := objectStoreInst.Bootstrap(ctx, examplePath); errBootstrap != nil {
			cancel()
			logStartupErrorf("failed to bootstrap object-backed config: %v", errBootstrap)
			return 1
		}
		cancel()
		log.Infof("Object store bootstrap completed successfully")
		configFilePath = objectStoreInst.ConfigPath()
		cfg, err = config.LoadConfigOptional(configFilePath, isCloudDeploy)
		if err == nil {
			if cfg == nil {
				cfg = &config.Config{}
			}
			cfg.AuthDir = objectStoreInst.AuthDir()
			log.Infof("object-backed token store enabled, bucket: %s", objectStoreBucket)
		}
	} else if useGitStore {
		log.Warn("git token store is experimental and uses go-git/v6 alpha; prefer the file, Postgres, or object store backend for production workloads")
		if gitStoreLocalPath == "" {
			if writableBase != "" {
				gitStoreLocalPath = writableBase
			} else {
				gitStoreLocalPath = wd
			}
		}
		gitStoreRoot = filepath.Join(gitStoreLocalPath, "gitstore")
		authDir := filepath.Join(gitStoreRoot, "auths")
		gitStoreInst = store.NewGitTokenStore(gitStoreRemoteURL, gitStoreUser, gitStorePassword, gitStoreBranch)
		gitStoreInst.SetBaseDir(authDir)
		if errRepo := gitStoreInst.EnsureRepository(); errRepo != nil {
			logStartupErrorf("failed to prepare git token store: %v", errRepo)
			return 1
		}
		configFilePath = gitStoreInst.ConfigPath()
		if configFilePath == "" {
			configFilePath = filepath.Join(gitStoreRoot, "config", "config.yaml")
		}
		if _, statErr := os.Stat(configFilePath); errors.Is(statErr, fs.ErrNotExist) {
			examplePath := filepath.Join(wd, "config.example.yaml")
			if _, errExample := os.Stat(examplePath); errExample != nil {
				logStartupErrorf("failed to find template config file: %v", errExample)
				return 1
			}
			if errCopy := misc.CopyConfigTemplate(examplePath, configFilePath); errCopy != nil {
				logStartupErrorf("failed to bootstrap git-backed config: %v", errCopy)
				return 1
			}
			if errCommit := gitStoreInst.PersistConfig(context.Background()); errCommit != nil {
				logStartupErrorf("failed to commit initial git-backed config: %v", errCommit)
				return 1
			}
			log.Infof("git-backed config initialized from template: %s", configFilePath)
		} else if statErr != nil {
			logStartupErrorf("failed to inspect git-backed config: %v", statErr)
			return 1
		}
		cfg, err = config.LoadConfigOptional(configFilePath, isCloudDeploy)
		if err == nil {
			cfg.AuthDir = gitStoreInst.AuthDir()
			log.Infof("git-backed token store enabled, repository path: %s", gitStoreRoot)
		}
	} else if configPath != "" {
		configFilePath = configPath
		cfg, err = config.LoadConfigOptional(configPath, isCloudDeploy)
	} else {
		wd, err = os.Getwd()
		if err != nil {
			logStartupErrorf("failed to get working directory: %v", err)
			return 1
		}
		configFilePath = filepath.Join(wd, "config.yaml")
		cfg, err = config.LoadConfigOptional(configFilePath, isCloudDeploy)
	}
	if err != nil {
		logStartupErrorf("failed to load config: %v", err)
		return 1
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	if value, ok := lookupEnv("IGNORED_AUTH_JSON_PATHS", "ignored_auth_json_paths"); ok {
		cfg.IgnoredAuthJSONPaths = append(cfg.IgnoredAuthJSONPaths, authfiles.ParseAuxiliaryJSONPathsEnv(value)...)
	}
	authfiles.SetIgnoredAuxiliaryJSONPaths(cfg.IgnoredAuthJSONPaths)

	// Override port and host from environment variables if set.
	// Environment variables take precedence over config file values.
	if value, ok := lookupEnv("PORT"); ok {
		if port, err := strconv.Atoi(value); err == nil && port > 0 && port <= 65535 {
			cfg.Port = port
			log.Infof("Port overridden by environment variable PORT=%d", port)
		} else {
			log.Warnf("Invalid PORT environment variable value %q, using config value %d", value, cfg.Port)
		}
	}
	if value, ok := lookupEnv("HOST"); ok {
		cfg.Host = value
		log.Infof("Host overridden by environment variable HOST=%s", value)
	}

	// In cloud deploy mode, check if we have a valid configuration
	var configFileExists bool
	if isCloudDeploy {
		if configLoadedFromHome && cfg != nil {
			configFileExists = cfg.Port != 0
		} else {
			if info, errStat := os.Stat(configFilePath); errStat != nil {
				// Don't mislead: API server will not start until configuration is provided.
				log.Info("Cloud deploy mode: No configuration file detected; standing by for configuration")
				configFileExists = false
			} else if info.IsDir() {
				log.Info("Cloud deploy mode: Config path is a directory; standing by for configuration")
				configFileExists = false
			} else if cfg.Port == 0 {
				// LoadConfigOptional returns empty config when file is empty or invalid.
				// Config file exists but is empty or invalid; treat as missing config
				log.Info("Cloud deploy mode: Configuration file is empty or invalid; standing by for valid configuration")
				configFileExists = false
			} else {
				log.Info("Cloud deploy mode: Configuration file detected; starting service")
				configFileExists = true
			}
		}
	}

	usageDB, authDirResolved, errUsage := prepareRuntimeAuthDirAndUsageDatabase(cfg, usePostgresStore, pgStoreDSN, useGitStore, gitStoreInst, useObjectStore, objectStoreInst)
	if errUsage != nil {
		if authDirResolved {
			log.WithError(errUsage).Error("failed to init usage database")
		} else {
			logStartupErrorf("failed to resolve auth directory: %v", errUsage)
			return 1
		}
	} else if cfg.UsageStatisticsEnabled && usageDB != nil {
		usage.SetStatisticsEnabled(cfg.UsageStatisticsEnabled)
		if errRestore := usage.RestoreRequestStatistics(context.Background(), usageDB, usage.GetRequestStatistics()); errRestore != nil {
			log.WithError(errRestore).Warn("failed to restore in-memory usage statistics from database")
		}
		usage.RegisterRequestStatisticsPlugin()
		persister := usage.NewDBUsagePersister(usageDB)
		usage.StartPersistence(persister, 0)
		coreusage.SetDefaultManagerDB(usageDB)
		log.Info("usage database initialized")
	}
	usage.SetStatisticsEnabled(cfg.UsageStatisticsEnabled)
	redisqueue.SetUsageStatisticsEnabled(cfg.UsageStatisticsEnabled)
	redisqueue.SetRetentionSeconds(cfg.RedisUsageQueueRetentionSeconds)
	coreauth.SetQuotaCooldownDisabled(cfg.DisableCooling)

	if err = logging.ConfigureLogOutput(cfg); err != nil {
		logStartupErrorf("failed to configure log output: %v", err)
		return 1
	}

	log.Infof("CLIProxyAPI Version: %s, Commit: %s, BuiltAt: %s", buildinfo.Version, buildinfo.Commit, buildinfo.BuildDate)

	// Set the log level based on the configuration.
	util.SetLogLevel(cfg)
	githubauth.SetToken(cfg.GitHubToken)
	managementasset.SetCurrentConfig(cfg)

	// Create login options to be used in authentication flows.
	options := &cmd.LoginOptions{
		NoBrowser:    noBrowser,
		CallbackPort: oauthCallbackPort,
	}

	// Register the shared token store once so all components use the same persistence backend.
	if usePostgresStore {
		sdkAuth.RegisterTokenStore(pgStoreInst)
	} else if useObjectStore {
		sdkAuth.RegisterTokenStore(objectStoreInst)
	} else if useGitStore {
		sdkAuth.RegisterTokenStore(gitStoreInst)
	} else {
		sdkAuth.RegisterTokenStore(sdkAuth.NewFileTokenStore())
	}

	// Register built-in access providers before constructing services.
	configaccess.Register(&cfg.SDKConfig)

	// Handle different command modes based on the provided flags.

	if vertexImport != "" {
		// Handle Vertex service account import
		cmd.DoVertexImport(cfg, vertexImport, vertexImportPrefix)
	} else if login {
		// Handle Google/Gemini login
		cmd.DoLogin(cfg, projectID, options)
	} else if antigravityLogin {
		// Handle Antigravity login
		cmd.DoAntigravityLogin(cfg, options)
	} else if githubCopilotLogin {
		// Handle GitHub Copilot login
		cmd.DoGitHubCopilotLogin(cfg, options)
	} else if codeBuddyLogin {
		cmd.DoCodeBuddyLogin(cfg, options)
	} else if codeBuddyAILogin {
		cmd.DoCodeBuddyAILogin(cfg, options)
	} else if codexLogin {
		// Handle Codex login
		cmd.DoCodexLogin(cfg, options)
	} else if codexDeviceLogin {
		// Handle Codex device-code login
		cmd.DoCodexDeviceLogin(cfg, options)
	} else if claudeLogin {
		// Handle Claude login
		cmd.DoClaudeLogin(cfg, options)
	} else if kiloLogin {
		cmd.DoKiloLogin(cfg, options)
	} else if iflowLogin {
		cmd.DoIFlowLogin(cfg, options)
	} else if iflowCookie {
		cmd.DoIFlowCookieAuth(cfg, options)
	} else if gitlabLogin {
		cmd.DoGitLabLogin(cfg, options)
	} else if gitlabTokenLogin {
		cmd.DoGitLabTokenLogin(cfg, options)
	} else if kimiLogin {
		cmd.DoKimiLogin(cfg, options)
	} else if kimiAILogin {
		cmd.DoKimiAILogin(cfg, options)
	} else if cursorLogin {
		cmd.DoCursorLogin(cfg, options)
	} else if kiroLogin {
		setKiroIncognitoMode(cfg, useIncognito, noIncognito)
		kiro.InitFingerprintConfig(cfg)
		cmd.DoKiroLogin(cfg, options)
	} else if kiroGoogleLogin {
		setKiroIncognitoMode(cfg, useIncognito, noIncognito)
		kiro.InitFingerprintConfig(cfg)
		cmd.DoKiroGoogleLogin(cfg, options)
	} else if kiroAWSLogin {
		setKiroIncognitoMode(cfg, useIncognito, noIncognito)
		kiro.InitFingerprintConfig(cfg)
		cmd.DoKiroAWSLogin(cfg, options)
	} else if kiroAWSAuthCode {
		setKiroIncognitoMode(cfg, useIncognito, noIncognito)
		kiro.InitFingerprintConfig(cfg)
		cmd.DoKiroAWSAuthCodeLogin(cfg, options)
	} else if kiroImport {
		kiro.InitFingerprintConfig(cfg)
		cmd.DoKiroImport(cfg, options)
	} else if kiroIDCLogin {
		setKiroIncognitoMode(cfg, useIncognito, noIncognito)
		kiro.InitFingerprintConfig(cfg)
		cmd.DoKiroIDCLogin(cfg, options, kiroIDCStartURL, kiroIDCRegion, kiroIDCFlow)
	} else if btLogin {
		cmd.DoBTLogin(cfg)
	} else if qoderLogin {
		cmd.DoQoderLogin(cfg, options)
	} else if codeartsLogin {
		cmd.DoCodeArtsLogin(cfg, options)
	} else if codeartsAKSKLogin {
		cmd.DoCodeArtsAKSKLogin(cfg, options)
	} else if joycodeLogin {
		cmd.DoJoyCodeLogin(cfg, options)
	} else if xaiLogin {
		cmd.DoXAILogin(cfg, options)
	} else if commandCodeLogin {
		cmd.DoCommandCodeLogin(cfg, options)
	} else if devinLogin {
		cmd.DoDevinLogin(cfg, options)
	} else if alysisLogin {
		cmd.DoAlysisLogin(cfg, options)
	} else if metaLogin {
		cmd.DoMetaLogin(cfg, options)
	} else if qwenworkLogin {
		cmd.DoQwenworkLogin(cfg, options)
	} else {
		// In cloud deploy mode without config file, just wait for shutdown signals
		if isCloudDeploy && !configFileExists {
			// No config file available, just wait for shutdown
			cmd.WaitForCloudDeploy()
			return 0
		}
		if localModel && (!tuiMode || standalone) {
			log.Info("Local model mode: using embedded catalogs unless an explicit catalog source is configured")
		}
		if tuiMode {
			if standalone {
				// Standalone mode: start an embedded local server and connect TUI client to it.
				managementasset.StartAutoUpdater(context.Background(), configFilePath)
				if cfg.Timeouts.AntigravityVersionFetchSeconds > 0 {
					misc.SetAntigravityFetchTimeout(time.Duration(cfg.Timeouts.AntigravityVersionFetchSeconds) * time.Second)
				}
				misc.StartAntigravityVersionUpdater(context.Background())
				registry.SetLocalModelCatalogs(localModel)
				hook := tui.NewLogHook(2000)
				hook.SetFormatter(&logging.LogFormatter{})
				log.AddHook(hook)

				origStdout := os.Stdout
				origStderr := os.Stderr
				origLogOutput := log.StandardLogger().Out
				log.SetOutput(io.Discard)

				devNull, errOpenDevNull := os.Open(os.DevNull)
				if errOpenDevNull == nil {
					os.Stdout = devNull
					os.Stderr = devNull
				}

				restoreIO := func() {
					os.Stdout = origStdout
					os.Stderr = origStderr
					log.SetOutput(origLogOutput)
					if devNull != nil {
						_ = devNull.Close()
					}
				}

				localMgmtPassword := fmt.Sprintf("tui-%d-%d", os.Getpid(), time.Now().UnixNano())
				if password == "" {
					password = localMgmtPassword
				}

				cancel, done := cmd.StartServiceBackground(cfg, configFilePath, password, earlyBoundListener)

				client := tui.NewClient(cfg.Port, password)
				ready := false
				backoff := 100 * time.Millisecond
				for range 30 {
					if _, errGetConfig := client.GetConfig(); errGetConfig == nil {
						ready = true
						break
					}
					time.Sleep(backoff)
					if backoff < time.Second {
						backoff = time.Duration(float64(backoff) * 1.5)
					}
				}

				if !ready {
					restoreIO()
					cancel()
					<-done
					fmt.Fprintf(os.Stderr, "TUI error: embedded server is not ready\n")
					return 1
				}

				var errTUI error
				if errRun := tui.Run(cfg.Port, password, hook, origStdout); errRun != nil {
					restoreIO()
					fmt.Fprintf(os.Stderr, "TUI error: %v\n", errRun)
					errTUI = errRun
				} else {
					restoreIO()
				}

				cancel()
				<-done
				if errTUI != nil {
					return 1
				}
			} else {
				// Default TUI mode: pure management client.
				// The proxy server must already be running.
				if errRun := tui.Run(cfg.Port, password, nil, os.Stdout); errRun != nil {
					fmt.Fprintf(os.Stderr, "TUI error: %v\n", errRun)
					return 1
				}
			}
		} else {
			// Start the main proxy service
			managementasset.StartAutoUpdater(context.Background(), configFilePath)
			if cfg.Timeouts.AntigravityVersionFetchSeconds > 0 {
				misc.SetAntigravityFetchTimeout(time.Duration(cfg.Timeouts.AntigravityVersionFetchSeconds) * time.Second)
			}
			misc.StartAntigravityVersionUpdater(context.Background())
			registry.SetLocalModelCatalogs(localModel)
			registry.SetModelsRefreshInterval(time.Duration(cfg.Timeouts.ModelRegistryRefreshIntervalHours) * time.Hour)

			if cfg.AuthDir != "" {
				kiro.InitializeAndStart(cfg.AuthDir, cfg)
				defer kiro.StopGlobalRefreshManager()
			}
			if useGitStore {
				defer func() {
					if db := coreusage.DefaultManager().GetDB(); db != nil {
						if err := persistGitStoreUsageDatabase(gitStoreInst, db); err != nil {
							log.WithError(err).Warn("failed to persist usage database to git store")
						}
					}
				}()
			}
			if useObjectStore {
				defer func() {
					if db := coreusage.DefaultManager().GetDB(); db != nil {
						if err := persistObjectStoreUsageDatabase(objectStoreInst, db); err != nil {
							log.WithError(err).Warn("failed to persist usage database to object store")
						}
					}
				}()
			}

			if errStart := cmd.StartService(cfg, configFilePath, password, earlyBoundListener); errStart != nil {
				logStartupErrorf("proxy service error: %v", errStart)
				return 1
			}

			if homeClient != nil {
				// The bootstrap client is not owned by the runtime service. Close it after
				// the final startup report so it cannot retain an idle RESP connection.
				homeClient.Close()
				homeClient = nil
			}
		}
	}
	return 0
}

// modelCatalogUpdaterPlan decides which remote model catalogs should refresh.
func modelCatalogUpdaterPlan(localModel, homeEnabled bool) (startModels, startCodexClient, startDevin bool) {
	if localModel {
		return false, false, false
	}
	return !homeEnabled, true, !homeEnabled
}
