// events.go implements fsnotify event handling for config and auth file changes.
// It normalizes paths, debounces noisy events, and triggers reload/update logic.
package watcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	kiroauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/kiro"
	log "github.com/sirupsen/logrus"
)

func matchProvider(provider string, targets []string) (string, bool) {
	p := strings.ToLower(strings.TrimSpace(provider))
	for _, t := range targets {
		if strings.EqualFold(p, strings.TrimSpace(t)) {
			return p, true
		}
	}
	return p, false
}

func (w *Watcher) start(ctx context.Context) error {
	w.watchMu.Lock()
	if errAddConfig := w.watcher.Add(w.configPath); errAddConfig != nil {
		w.watchMu.Unlock()
		log.Errorf("failed to watch config file %s: %v", w.configPath, errAddConfig)
		return errAddConfig
	}
	configInfo, _ := os.Stat(w.configPath)
	configIsSymlink, configTarget := configSymlinkTarget(w.configPath)
	log.Debugf("watching config file: %s", w.configPath)

	authDir := w.currentAuthDir()
	if errAddAuthDir := w.watcher.Add(authDir); errAddAuthDir != nil {
		if errRemoveConfig := w.watcher.Remove(w.configPath); errRemoveConfig != nil {
			log.Debugf("failed to clean up config file watch %s: %v", w.configPath, errRemoveConfig)
		}
		w.watchMu.Unlock()
		log.Errorf("failed to watch auth directory %s: %v", authDir, errAddAuthDir)
		return errAddAuthDir
	}
	log.Debugf("watching auth directory: %s", authDir)

	// Editing tools and config managers replace config files atomically (write to
	// a temp file, then rename over the target). A file-only watch follows the old
	// inode and stops receiving events after the first replacement, so also watch
	// the parent directory and re-attach the file watch when the inode changes.
	watchedConfigDir := ""
	configDir := filepath.Dir(filepath.Clean(strings.TrimSpace(w.configPath)))
	if w.sameNormalizedAuthPath(configDir, authDir) {
		watchedConfigDir = authDir
	} else {
		if absConfigDir, errAbsConfigDir := filepath.Abs(configDir); errAbsConfigDir == nil {
			configDir = absConfigDir
		}
		if errAddConfigDir := w.watcher.Add(configDir); errAddConfigDir != nil {
			log.Warnf("failed to watch config directory %s for %s; falling back to file watch only: %v", configDir, w.configPath, errAddConfigDir)
		} else {
			watchedConfigDir = configDir
			log.Debugf("watching config directory %s for config file: %s", configDir, w.configPath)
		}
	}

	w.started = true
	w.watchedConfigFile = w.configPath
	w.watchedConfigTarget = configTarget
	w.watchedConfigIsSymlink = configIsSymlink
	w.watchedConfigInfo = configInfo
	w.watchedConfigDir = watchedConfigDir
	w.watchedAuthDir = authDir
	w.watchMu.Unlock()

	w.watchKiroIDETokenFile()

	go w.processEvents(ctx)

	w.reloadClients(true, nil, false)
	return nil
}

// configSymlinkTarget reports whether path is a symlink and, when it is, the
// cleaned absolute target it resolves to.
func configSymlinkTarget(path string) (bool, string) {
	linfo, errLstat := os.Lstat(path)
	if errLstat != nil || linfo.Mode()&os.ModeSymlink == 0 {
		return false, ""
	}
	link, errReadlink := os.Readlink(path)
	if errReadlink != nil || strings.TrimSpace(link) == "" {
		return true, ""
	}
	if !filepath.IsAbs(link) {
		link = filepath.Join(filepath.Dir(path), link)
	}
	return true, filepath.Clean(link)
}

// removeConfigFileWatchLocked drops the tracked config file and symlink-target
// watches. The caller must hold watchMu.
func (w *Watcher) removeConfigFileWatchLocked() {
	if w.watchedConfigFile != "" {
		if errRemove := w.watcher.Remove(w.watchedConfigFile); errRemove != nil {
			log.Debugf("failed to remove previous config file watch %s: %v", w.watchedConfigFile, errRemove)
		}
	}
	if w.watchedConfigTarget != "" && !w.sameNormalizedAuthPath(w.watchedConfigTarget, w.watchedConfigFile) {
		if errRemoveTarget := w.watcher.Remove(w.watchedConfigTarget); errRemoveTarget != nil {
			log.Debugf("failed to remove previous config symlink target watch %s: %v", w.watchedConfigTarget, errRemoveTarget)
		}
	}
	w.watchedConfigFile = ""
	w.watchedConfigTarget = ""
	w.watchedConfigInfo = nil
}

// refreshConfigFileWatch re-attaches the config file watch when the path now
// refers to a different inode (atomic rename) or when it disappeared. It reports
// whether the config file currently exists.
func (w *Watcher) refreshConfigFileWatch() bool {
	if w == nil || w.watcher == nil || w.stopped.Load() {
		return false
	}
	curInfo, errStat := os.Stat(w.configPath)
	curIsSymlink, curTarget := configSymlinkTarget(w.configPath)
	w.watchMu.Lock()
	defer w.watchMu.Unlock()
	if !w.started || w.stopped.Load() || w.watcher == nil {
		return errStat == nil
	}
	if errStat != nil {
		w.removeConfigFileWatchLocked()
		w.watchedConfigIsSymlink = curIsSymlink
		return false
	}
	if w.watchedConfigFile != "" && w.watchedConfigInfo != nil && os.SameFile(w.watchedConfigInfo, curInfo) {
		w.watchedConfigIsSymlink = curIsSymlink
		return true
	}
	w.removeConfigFileWatchLocked()
	if errAdd := w.watcher.Add(w.configPath); errAdd != nil {
		log.Debugf("failed to re-watch config file %s: %v", w.configPath, errAdd)
		w.watchedConfigIsSymlink = curIsSymlink
		return true
	}
	w.watchedConfigFile = w.configPath
	w.watchedConfigTarget = curTarget
	w.watchedConfigIsSymlink = curIsSymlink
	w.watchedConfigInfo = curInfo
	log.Debugf("re-attached config file watch: %s", w.configPath)
	return true
}

// isConfigEventPath reports whether an event path refers to the config file.
// Besides a direct normalized match it accepts a case-variant filename in the
// same directory when both paths resolve to the same file, which covers
// case-insensitive volumes where fsnotify reports a different casing.
func (w *Watcher) isConfigEventPath(normalizedName, normalizedConfigPath string) bool {
	if normalizedName == "" || normalizedConfigPath == "" {
		return false
	}
	if normalizedName == normalizedConfigPath {
		return true
	}
	if filepath.Base(normalizedName) == filepath.Base(normalizedConfigPath) {
		return w.sameNormalizedAuthPath(normalizedName, normalizedConfigPath)
	}
	if !strings.EqualFold(filepath.Base(normalizedName), filepath.Base(normalizedConfigPath)) {
		return false
	}
	if !w.sameNormalizedAuthPath(filepath.Dir(normalizedName), filepath.Dir(normalizedConfigPath)) {
		return false
	}
	eventInfo, errEventStat := os.Stat(normalizedName)
	if errEventStat != nil {
		return false
	}
	configInfo, errConfigStat := os.Stat(w.configPath)
	if errConfigStat != nil {
		return false
	}
	return os.SameFile(eventInfo, configInfo)
}

func (w *Watcher) watchKiroIDETokenFile() {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		log.Debugf("failed to get home directory for Kiro IDE token watch: %v", err)
		return
	}

	kiroTokenDir := filepath.Join(homeDir, ".aws", "sso", "cache")

	if _, statErr := os.Stat(kiroTokenDir); os.IsNotExist(statErr) {
		log.Debugf("Kiro IDE token directory does not exist: %s", kiroTokenDir)
		return
	}

	if errAdd := w.watcher.Add(kiroTokenDir); errAdd != nil {
		log.Debugf("failed to watch Kiro IDE token directory %s: %v", kiroTokenDir, errAdd)
		return
	}
	log.Debugf("watching Kiro IDE token directory: %s", kiroTokenDir)
}

func (w *Watcher) processEvents(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-w.watcher.Events:
			if !ok {
				return
			}
			w.handleEvent(event)
		case errWatch, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
			log.Errorf("file watcher error: %v", errWatch)
		}
	}
}

func (w *Watcher) handleEvent(event fsnotify.Event) {
	// Filter only relevant events: config file or auth-dir JSON files.
	configOps := fsnotify.Write | fsnotify.Create | fsnotify.Rename
	normalizedName := w.normalizeAuthPath(event.Name)
	normalizedConfigPath := w.normalizeAuthPath(w.configPath)
	normalizedAuthDir := w.normalizeAuthPath(w.currentAuthDir())
	isConfigPath := w.isConfigEventPath(normalizedName, normalizedConfigPath)
	isConfigEvent := isConfigPath && event.Op&configOps != 0
	isConfigRemove := isConfigPath && event.Op&fsnotify.Remove != 0
	authOps := fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename
	isAuthJSON := filepath.Dir(normalizedName) == normalizedAuthDir && strings.HasSuffix(normalizedName, ".json") && event.Op&authOps != 0
	isKiroIDEToken := w.isKiroIDETokenFile(event.Name) && event.Op&authOps != 0
	if !isConfigEvent && !isConfigRemove && !isAuthJSON && !isKiroIDEToken {
		// Ignore unrelated files (e.g., cookie snapshots *.cookie) and other noise.
		return
	}

	if isKiroIDEToken {
		w.handleKiroIDETokenChange(event)
		return
	}

	now := time.Now()
	log.Debugf("file system event detected: %s %s", event.Op.String(), event.Name)

	// Handle config file changes. A Remove on the old inode is what an atomic
	// replace surfaces first, so refresh the file watch and reload when the path
	// is live again.
	if isConfigEvent || isConfigRemove {
		exists := w.refreshConfigFileWatch()
		if isConfigEvent || exists {
			log.Debugf("config file change details - operation: %s, timestamp: %s", event.Op.String(), now.Format("2006-01-02 15:04:05.000"))
			w.scheduleConfigReload()
		}
		return
	}

	// Handle auth directory changes incrementally (.json only)
	w.observeAuthFile(event.Name)

	if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
		if w.shouldDebounceRemove(normalizedName, now) {
			log.Debugf("debouncing remove event for %s", filepath.Base(event.Name))
			return
		}
		// Atomic replace on some platforms may surface as Rename (or Remove) before the new file is ready.
		// Wait briefly; if the path exists again, treat as an update instead of removal.
		time.Sleep(replaceCheckDelay)
		if _, statErr := os.Stat(event.Name); statErr == nil {
			if unchanged, errSame := w.authFileUnchanged(event.Name); errSame == nil && unchanged {
				log.Debugf("auth file unchanged (hash match), skipping reload: %s", filepath.Base(event.Name))
				return
			}
			log.Infof("auth file changed (%s): %s, processing incrementally", event.Op.String(), filepath.Base(event.Name))
			w.addOrUpdateClient(event.Name)
			return
		}
		if !w.isKnownAuthFile(event.Name) {
			log.Debugf("ignoring remove for unknown auth file: %s", filepath.Base(event.Name))
			return
		}
		log.Infof("auth file changed (%s): %s, processing incrementally", event.Op.String(), filepath.Base(event.Name))
		w.removeClient(event.Name)
		return
	}
	if event.Op&(fsnotify.Create|fsnotify.Write) != 0 {
		if unchanged, errSame := w.authFileUnchanged(event.Name); errSame == nil && unchanged {
			log.Debugf("auth file unchanged (hash match), skipping reload: %s", filepath.Base(event.Name))
			return
		}
		log.Infof("auth file changed (%s): %s, processing incrementally", event.Op.String(), filepath.Base(event.Name))
		w.addOrUpdateClient(event.Name)
	}
}

func (w *Watcher) isKiroIDETokenFile(path string) bool {
	normalized := filepath.ToSlash(path)
	return strings.HasSuffix(normalized, "kiro-auth-token.json") && strings.Contains(normalized, ".aws/sso/cache")
}

func (w *Watcher) handleKiroIDETokenChange(event fsnotify.Event) {
	log.Debugf("Kiro IDE token file event detected: %s %s", event.Op.String(), event.Name)

	if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
		time.Sleep(replaceCheckDelay)
		if _, statErr := os.Stat(event.Name); statErr != nil {
			log.Debugf("Kiro IDE token file removed: %s", event.Name)
			return
		}
	}

	// Use retry logic to handle file lock contention (e.g., Kiro IDE writing the file)
	// This prevents "being used by another process" errors on Windows
	tokenData, err := kiroauth.LoadKiroIDETokenWithRetry(10, 50*time.Millisecond)
	if err != nil {
		log.Debugf("failed to load Kiro IDE token after change: %v", err)
		return
	}

	log.Infof("Kiro IDE token file updated, access token refreshed (provider: %s)", tokenData.Provider)

	w.refreshAuthState(true)

	w.clientsMutex.RLock()
	cfg := w.config
	w.clientsMutex.RUnlock()

	if w.reloadCallback != nil && cfg != nil {
		log.Debugf("triggering server update callback after Kiro IDE token change")
		w.reloadCallback(cfg)
	}
}

// observeAuthFile invalidates in-flight scans even if hash or content deduplication
// suppresses an update. It must not invalidate an otherwise valid queued auth event.
func (w *Watcher) observeAuthFile(path string) {
	normalized := w.normalizeAuthPath(path)
	if normalized == "" {
		return
	}
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	if w.fileObservations == nil {
		w.fileObservations = make(map[string]uint64)
	}
	w.fileObservations[normalized]++
	if w.activeAuthScans > 0 {
		// A reload may cache a hash before publishing its auth. Force the event
		// to parse it even if the scan finishes first, retaining the known path.
		if _, known := w.lastAuthHashes[normalized]; known {
			w.lastAuthHashes[normalized] = ""
		}
	}
}

func (w *Watcher) authFileUnchanged(path string) (bool, error) {
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		return false, errRead
	}
	if len(data) == 0 {
		return false, nil
	}
	sum := sha256.Sum256(data)
	curHash := hex.EncodeToString(sum[:])

	normalized := w.normalizeAuthPath(path)
	w.clientsMutex.RLock()
	prevHash, ok := w.lastAuthHashes[normalized]
	w.clientsMutex.RUnlock()
	if ok && prevHash == curHash {
		return true, nil
	}
	return false, nil
}

func (w *Watcher) isKnownAuthFile(path string) bool {
	normalized := w.normalizeAuthPath(path)
	w.clientsMutex.RLock()
	defer w.clientsMutex.RUnlock()
	_, ok := w.lastAuthHashes[normalized]
	return ok
}

func (w *Watcher) normalizeAuthPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if runtime.GOOS == "windows" {
		cleaned = strings.TrimPrefix(cleaned, `\\?\`)
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

func (w *Watcher) shouldDebounceRemove(normalizedPath string, now time.Time) bool {
	if normalizedPath == "" {
		return false
	}
	w.clientsMutex.Lock()
	if w.lastRemoveTimes == nil {
		w.lastRemoveTimes = make(map[string]time.Time)
	}
	if last, ok := w.lastRemoveTimes[normalizedPath]; ok {
		if now.Sub(last) < authRemoveDebounceWindow {
			w.clientsMutex.Unlock()
			return true
		}
	}
	w.lastRemoveTimes[normalizedPath] = now
	if len(w.lastRemoveTimes) > 128 {
		cutoff := now.Add(-2 * authRemoveDebounceWindow)
		for p, t := range w.lastRemoveTimes {
			if t.Before(cutoff) {
				delete(w.lastRemoveTimes, p)
			}
		}
	}
	w.clientsMutex.Unlock()
	return false
}
