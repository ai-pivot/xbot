package plugin

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	log "xbot/logger"
)

// ---------------------------------------------------------------------------
// PluginManager — central lifecycle coordinator for all plugins
// ---------------------------------------------------------------------------

// PluginEntry tracks a loaded plugin and its state.
type PluginEntry struct {
	Manifest    *PluginManifest
	Plugin      Plugin
	Context     *pluginContextImpl
	State       PluginState
	Dir         string // plugin directory on disk
	stateMu     sync.Mutex
	retryCount  int       // number of consecutive retry attempts
	lastError   error     // most recent error
	lastErrorAt time.Time // when the last error occurred
}

// PluginManager discovers, loads, activates, and manages plugins.
// Integration with xbot subsystems is done via plugin.WireAll() or
// individual Wire* functions in integration.go.
type PluginManager struct {
	mu        sync.RWMutex
	entries   map[string]*PluginEntry // pluginID → entry
	xbotHome  string
	extraDirs []string        // additional plugin search directories
	disabled  map[string]bool // plugin IDs to skip

	// Factory for creating plugin runtimes
	runtimeFactory RuntimeFactory
	bus            *PluginEventBus

	// Auto-retry configuration
	autoRetry     bool
	maxRetries    int
	retryCancel   context.CancelFunc // stops the retry goroutine
	retryMu       sync.Mutex         // protects autoRetry/maxRetries/retryCancel
	retryInterval time.Duration      // scan interval for retry loop (default 5s)
	auditLog      *AuditLogger

	// Rate limiting and quota (optional; nil = no enforcement)
	rateLimiter  *PluginRateLimiter
	quotaManager *PluginQuotaManager
	configStore  *PluginConfigStore
	notifier     *PluginEventNotifier

	// Per-tenant event buses for tenant-scoped plugin-to-plugin communication.
	tenantBuses   map[int64]*PluginEventBus
	tenantBusesMu sync.RWMutex

	// wiredTenants tracks which tenants have already had their plugin tools wired.
	wiredTenants   map[int64]bool
	wiredTenantsMu sync.Mutex

	activationOrder []string // topological activation order (computed after Discover)

	// UI widget registry — shared across all plugins
	widgetRegistry *WidgetRegistry

	// logMgr manages per-plugin log writers and unified cleanup.
	logMgr *pluginLogManager

	// onReloadCallbacks are called after ReloadAll completes successfully.
	onReloadCallbacks []func()
	onReloadMu        sync.Mutex
}

// RuntimeFactory creates Plugin instances for different runtime types.
type RuntimeFactory interface {
	Create(manifest *PluginManifest, dir string) (Plugin, error)
}

// WorkDirAware is an optional interface for plugins that need to know
// when the working directory changes. Script plugins implement this to
// immediately re-execute instead of waiting for the next timer tick.
type WorkDirAware interface {
	OnWorkDirChanged(dir string)
}

// NewPluginManager creates a new PluginManager.
func NewPluginManager(xbotHome string) *PluginManager {
	auditPath := filepath.Join(xbotHome, "plugins", "audit.jsonl")
	al, err := NewAuditLogger(auditPath)
	if err != nil {
		log.WithField("path", auditPath).Warn("Failed to create audit logger: ", err)
	}

	return &PluginManager{
		entries:        make(map[string]*PluginEntry),
		disabled:       make(map[string]bool),
		xbotHome:       xbotHome,
		bus:            NewPluginEventBus(),
		retryInterval:  5 * time.Second,
		auditLog:       al,
		configStore:    NewPluginConfigStore(xbotHome),
		notifier:       NewPluginEventNotifier(),
		widgetRegistry: NewWidgetRegistry(),
		tenantBuses:    make(map[int64]*PluginEventBus),
		logMgr:         newPluginLogManager(xbotHome, DefaultPluginLogMaxAge),
	}
}

// SetRuntimeFactory sets the runtime factory for creating plugin instances.
func (pm *PluginManager) SetRuntimeFactory(factory RuntimeFactory) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.runtimeFactory = factory
}

// SetWorkDir is deprecated. PluginManager no longer caches CWD internally.
// CWD is now managed by TenantSession as the single source of truth.
// Kept for backward compatibility only.
func (pm *PluginManager) SetWorkDir(wd string) {
	// no-op
}

// RefreshWorkDir updates the working directory on ALL active plugin contexts.
// Call this when the session CWD changes (e.g. after Cd) so script plugins
// re-execute in the new directory.
// Also signals WorkDirAware plugins to immediately refresh their output.
// Widget push is handled by each plugin's notifyUpdated callback after it
// finishes re-executing (debounce=200ms, effectively immediate).
func (pm *PluginManager) RefreshWorkDir(wd, channel, chatID string, tenantID int64) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for _, entry := range pm.entries {
		if entry.Context != nil {
			entry.Context.SetSessionMetadata(wd, channel, chatID, tenantID)
		}
		// Signal WorkDirAware plugins to immediately re-execute
		if aware, ok := entry.Plugin.(WorkDirAware); ok {
			aware.OnWorkDirChanged(wd)
		}
	}
}

// RefreshTenantID is deprecated. PluginManager no longer caches tenant ID internally.
// CWD and tenant identity are now managed by TenantSession as the single source of truth.
// Kept for backward compatibility only.
func (pm *PluginManager) RefreshTenantID(tenantID int64) {
	// no-op
}

// IsTenantWired returns true if the given tenant already has its plugin tools wired.
func (pm *PluginManager) IsTenantWired(tenantID int64) bool {
	if tenantID == 0 {
		return true // global tools always wired at startup
	}
	pm.wiredTenantsMu.Lock()
	defer pm.wiredTenantsMu.Unlock()
	return pm.wiredTenants[tenantID]
}

// MarkTenantWired records that the given tenant has had its plugin tools wired.
func (pm *PluginManager) MarkTenantWired(tenantID int64) {
	if tenantID == 0 {
		return
	}
	pm.wiredTenantsMu.Lock()
	defer pm.wiredTenantsMu.Unlock()
	if pm.wiredTenants == nil {
		pm.wiredTenants = make(map[int64]bool)
	}
	pm.wiredTenants[tenantID] = true
}

// Bus returns the global plugin event bus.
func (pm *PluginManager) Bus() *PluginEventBus {
	return pm.bus
}

// EventBusFor returns a tenant-scoped PluginEventBus. If no bus exists
// for the given tenantID, a new one is created. This enables per-tenant
// isolation of plugin-to-plugin events.
func (pm *PluginManager) EventBusFor(tenantID int64) *PluginEventBus {
	if tenantID == 0 {
		return pm.bus
	}
	pm.tenantBusesMu.RLock()
	b, ok := pm.tenantBuses[tenantID]
	pm.tenantBusesMu.RUnlock()
	if ok {
		return b
	}
	pm.tenantBusesMu.Lock()
	defer pm.tenantBusesMu.Unlock()
	// Double-check under write lock
	if b, ok = pm.tenantBuses[tenantID]; ok {
		return b
	}
	b = NewPluginEventBus()
	pm.tenantBuses[tenantID] = b
	return b
}

// AuditLog returns the audit logger, or nil if initialization failed.
func (pm *PluginManager) AuditLog() *AuditLogger {
	return pm.auditLog
}

// OnPluginEvent registers a callback to receive plugin lifecycle events.
// Returns an error if callback is nil.
func (pm *PluginManager) OnPluginEvent(callback PluginEventCallback) error {
	return pm.notifier.Subscribe(callback)
}

// RemoveOnPluginEvent removes a previously registered lifecycle event callback.
func (pm *PluginManager) RemoveOnPluginEvent(callback PluginEventCallback) error {
	return pm.notifier.Unsubscribe(callback)
}

// notifyEvent sends a lifecycle event via the notifier.
func (pm *PluginManager) notifyEvent(typ PluginEventType, pluginID string, err error, data any) {
	if pm.notifier == nil {
		return
	}
	event := PluginEvent{
		Type:      typ,
		PluginID:  pluginID,
		Timestamp: time.Now(),
		Data:      data,
	}
	if err != nil {
		event.Error = err
	}
	pm.notifier.Notify(event)
}

// audit records an audit entry if the audit logger is available.
func (pm *PluginManager) audit(pluginID, action string, details map[string]any, err error) {
	if pm.auditLog == nil {
		return
	}
	entry := AuditEntry{
		PluginID: pluginID,
		Action:   action,
		Details:  details,
	}
	if err != nil {
		entry.Error = err.Error()
	}
	pm.auditLog.Log(entry)
}

// ---------------------------------------------------------------------------
// Auto-Retry
// ---------------------------------------------------------------------------

// SetAutoRetry enables or disables automatic retry for plugins in error state.
// When enabled, a background goroutine periodically scans error-state plugins
// and attempts to reactivate them with exponential backoff.
// maxRetries: maximum retry attempts per plugin (0 = unlimited).
func (pm *PluginManager) SetAutoRetry(enabled bool, maxRetries int) {
	pm.retryMu.Lock()
	defer pm.retryMu.Unlock()

	// Stop existing goroutine if running
	if pm.retryCancel != nil {
		pm.retryCancel()
		pm.retryCancel = nil
	}

	pm.autoRetry = enabled
	if maxRetries < 0 {
		maxRetries = 0
	}
	pm.maxRetries = maxRetries

	if enabled {
		ctx, cancel := context.WithCancel(context.Background())
		pm.retryCancel = cancel
		go pm.retryLoop(ctx)
		log.Info("Plugin auto-retry enabled")
	}
}

// SetRetryInterval sets the scan interval for the auto-retry loop.
// Intended for testing; production code should use the default (5s).
func (pm *PluginManager) SetRetryInterval(d time.Duration) {
	pm.retryMu.Lock()
	defer pm.retryMu.Unlock()
	if d > 0 {
		pm.retryInterval = d
	}
}

const (
	retryInitialDelay = 1 * time.Second
	retryMaxDelay     = 30 * time.Second
)

// retryLoop periodically scans for error-state plugins and attempts reactivation.
func (pm *PluginManager) retryLoop(ctx context.Context) {
	pm.retryMu.Lock()
	interval := pm.retryInterval
	pm.retryMu.Unlock()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pm.retryErrorPlugins(ctx)
		}
	}
}

// retryErrorPlugins scans all entries and retries activation for error-state plugins.
func (pm *PluginManager) retryErrorPlugins(ctx context.Context) {
	pm.retryMu.Lock()
	maxRetries := pm.maxRetries
	pm.retryMu.Unlock()

	entries := pm.ListPlugins()
	for _, entry := range entries {
		entry.stateMu.Lock()
		if entry.State != StateError {
			entry.stateMu.Unlock()
			continue
		}
		if maxRetries > 0 && entry.retryCount >= maxRetries {
			entry.stateMu.Unlock()
			continue
		}
		entry.retryCount++
		retryNum := entry.retryCount
		entry.stateMu.Unlock()

		// Exponential backoff: 1s * 2^(retryNum-1), capped at 30s
		shift := retryNum - 1
		if shift > 5 {
			shift = 5 // 2^5 = 32s, capped at retryMaxDelay (30s)
		}
		delay := retryInitialDelay * time.Duration(1<<uint(shift))
		if delay > retryMaxDelay {
			delay = retryMaxDelay
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}

		log.WithField("plugin", entry.Manifest.ID).
			WithField("attempt", retryNum).
			Info("Retrying plugin activation")

		// Reset to discovered and attempt activation
		entry.stateMu.Lock()
		entry.State = StateDiscovered
		entry.stateMu.Unlock()

		if err := pm.activate(ctx, entry); err != nil {
			entry.stateMu.Lock()
			entry.lastError = err
			entry.lastErrorAt = time.Now()
			entry.stateMu.Unlock()

			pm.notifyPluginError(entry, "activate", err)

			log.WithField("plugin", entry.Manifest.ID).
				WithField("attempt", retryNum).
				Warn("Plugin retry failed: ", err)
		} else {
			// Success — reset retry counter
			entry.stateMu.Lock()
			entry.retryCount = 0
			entry.lastError = nil
			entry.stateMu.Unlock()

			pm.notifyEvent(PluginEventActivated, entry.Manifest.ID, nil, map[string]any{"recovered": true, "attempt": retryNum})
			log.WithField("plugin", entry.Manifest.ID).
				WithField("attempt", retryNum).
				Info("Plugin recovered after retry")
		}
	}
}

// notifyPluginError invokes the plugin's error callback if registered.
func (pm *PluginManager) notifyPluginError(entry *PluginEntry, phase string, err error) {
	if entry.Context == nil {
		return
	}
	callback := entry.Context.GetErrorCallback()
	if callback == nil {
		return
	}

	// Run callback with panic recovery
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.WithField("plugin", entry.Manifest.ID).
					Warn("Plugin error callback panicked: ", r)
			}
		}()
		callback(context.Background(), fmt.Errorf("plugin %s [%s]: %w", entry.Manifest.ID, phase, err))
	}()
}

// AddSearchDirs adds additional directories to scan for plugins.
// Must be called before Discover().
func (pm *PluginManager) AddSearchDirs(dirs []string) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.extraDirs = append(pm.extraDirs, dirs...)
}

// DisablePlugins adds plugin IDs to the disabled list.
// Disabled plugins are skipped during activation.
func (pm *PluginManager) DisablePlugins(ids []string) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for _, id := range ids {
		pm.disabled[id] = true
		pm.audit(id, AuditDisable, nil, nil)
	}
}

// DisabledIDs returns the current set of disabled plugin IDs (deterministic order).
func (pm *PluginManager) DisabledIDs() []string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	ids := make([]string, 0, len(pm.disabled))
	for id := range pm.disabled {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ---------------------------------------------------------------------------
// Discovery & Loading
// ---------------------------------------------------------------------------

// Discover scans plugin directories and loads manifests.
// Returns the number of plugins discovered.
func (pm *PluginManager) Discover(ctx context.Context) (int, error) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	dirs := DefaultPluginDirs(pm.xbotHome)
	dirs = append(dirs, pm.extraDirs...)
	manifests := DiscoverPlugins(dirs)

	loaded := 0
	for _, m := range manifests {
		if _, exists := pm.entries[m.ID]; exists {
			// 多搜索路径下同一个插件 ID 出现多次是**正常**的：DefaultPluginDirs
			// 里 plugins/ 与 plugins/builtin/ 同时生效时，内置插件天然会被看到
			// 两遍。旧实现打 WARN（每次启动 12 条），把"用户装了两份"这种真冲突
			// 淹在噪声里。这里改为 debug 并记录两个来源目录，排查时能直接看出
			// 是哪份被采纳、哪份被忽略。
			log.WithField("plugin", m.ID).
				Debug("Plugin ID already registered by an earlier search path, skipping duplicate")
			continue
		}

		// Find plugin directory
		pluginDir := pm.findPluginDir(dirs, m.ID)

		entry := pm.newEntry(m, pluginDir, nil)

		// Create runtime instance
		if pm.runtimeFactory != nil {
			plugin, err := pm.runtimeFactory.Create(m, pluginDir)
			if err != nil {
				log.WithField("plugin", m.ID).Warn("Failed to create runtime: ", err)
				entry.State = StateError
				pm.entries[m.ID] = entry
				continue
			}
			entry.Plugin = plugin
		}

		// Disabled plugins MUST stay in the entries map (so the plugin panel can
		// list them and re-enable them), but must NOT be activated. StateInactive
		// makes ActivateAll skip them; enableEntry flips them back to
		// StateDiscovered and activates. The old `continue` here removed the
		// plugin from entries entirely → it vanished from the panel AND
		// SetPluginEnabled(.., true) failed with ErrPluginNotFound (deadlock).
		if pm.disabled[m.ID] {
			entry.State = StateInactive
			pm.entries[m.ID] = entry
			loaded++
			log.WithField("plugin", m.ID).Info("Plugin discovered (disabled)")
			continue
		}

		pm.entries[m.ID] = entry
		loaded++
		log.WithField("plugin", m.ID).Info("Plugin discovered")
	}

	// Resolve dependency activation order
	if err := pm.resolveActivationOrder(); err != nil {
		log.Error("Plugin dependency resolution failed: ", err)
		// Don't fail discovery — plugins are still loaded, just without guaranteed order
	}

	return loaded, nil
}

// newEntry creates a PluginEntry with storage, logger, and context.
// Shared by Discover, Register, Reload, and InstallPlugin.
func (pm *PluginManager) newEntry(m *PluginManifest, pluginDir string, p Plugin) *PluginEntry {
	storage, err := NewFileStorage(pluginDir)
	if err != nil {
		log.WithField("plugin", m.ID).Warn("Failed to create storage: ", err)
		storage = &noopStorage{}
	}
	entry := &PluginEntry{
		Manifest: m,
		State:    StateDiscovered,
		Dir:      pluginDir,
		Plugin:   p,
		Context:  newPluginContext(m, storage, newPluginLogger(m.ID, pm.logMgr), pm.bus, pm.configStore, pm),
	}
	entry.Context.SetWidgetRegistry(pm.widgetRegistry)
	return entry
}

// findPluginDir locates the directory containing the plugin.
//
// ⛔ 数据目录遮蔽（2026-10-12 P0，用户定位）：`plugin/plog.go` 的插件日志目录建在
// **<xbotHome>/plugins/<id>/logs/**（即扫描目录之内）⇒ 那个目录同样 `IsDir()`，于是
// `<xbotHome>/plugins/<id>` 遮蔽了 `builtin/<id>` ⇒ 3 个 stdio/grpc 插件加载失败
// （`state=error`）、reload 报 `read manifest .../plugin.json: no such file or directory`，
// 正式包看起来"少插件"。
//
// 判据只能是**清单存在**：候选目录必须含 `plugin.json` 才算命中（与 InstallPluginFromZip
// 的 locatePluginDir 同一判据）。只改**路径选择**、不改任何语义：若所有候选都没有清单，
// 仍退回旧行为（第一个存在的目录 → dirs[0]/<id> → pluginID）。
func (pm *PluginManager) findPluginDir(dirs []string, pluginID string) string {
	firstExisting := ""
	for _, dir := range dirs {
		candidate := filepath.Join(dir, pluginID)
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		if firstExisting == "" {
			firstExisting = candidate
		}
		if _, err := os.Stat(filepath.Join(candidate, "plugin.json")); err == nil {
			return candidate
		}
	}
	if firstExisting != "" {
		return firstExisting
	}
	if len(dirs) == 0 {
		return pluginID
	}
	return filepath.Join(dirs[0], pluginID)
}

// ---------------------------------------------------------------------------
// Activation
// ---------------------------------------------------------------------------

// ActivateAll activates all plugins that have "onStart" in their activation events.
func (pm *PluginManager) ActivateAll(ctx context.Context) error {
	pm.mu.RLock()
	entries := make([]*PluginEntry, 0, len(pm.entries))
	if len(pm.activationOrder) > 0 {
		for _, id := range pm.activationOrder {
			if e, ok := pm.entries[id]; ok {
				entries = append(entries, e)
			}
		}
	} else {
		for _, e := range pm.entries {
			entries = append(entries, e)
		}
	}
	pm.mu.RUnlock()

	var errs []error
	for _, entry := range entries {
		entry.stateMu.Lock()
		if entry.State != StateDiscovered {
			entry.stateMu.Unlock()
			continue
		}
		entry.stateMu.Unlock()
		if !hasActivationEvent(entry.Manifest, "onStart") {
			continue
		}
		if err := pm.activate(ctx, entry); err != nil {
			errs = append(errs, fmt.Errorf("activate %s: %w", entry.Manifest.ID, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%d plugin(s) failed to activate: %v", len(errs), errs)
	}
	return nil
}

// ActivateForEvent activates plugins that match the given activation event.
// Called by the integration layer when events fire (onTool:xxx, onHook:xxx, etc.)
func (pm *PluginManager) ActivateForEvent(ctx context.Context, event string) error {
	pm.mu.RLock()
	var toActivate []*PluginEntry
	for _, e := range pm.entries {
		e.stateMu.Lock()
		isDiscovered := e.State == StateDiscovered
		e.stateMu.Unlock()
		if isDiscovered && hasActivationEvent(e.Manifest, event) {
			toActivate = append(toActivate, e)
		}
	}
	pm.mu.RUnlock()

	for _, entry := range toActivate {
		if err := pm.activate(ctx, entry); err != nil {
			log.WithField("plugin", entry.Manifest.ID).Error("Activation failed: ", err)
		}
	}
	return nil
}

func (pm *PluginManager) activate(ctx context.Context, entry *PluginEntry) error {
	if entry.Plugin == nil {
		entry.stateMu.Lock()
		entry.State = StateError
		entry.lastError = fmt.Errorf("no runtime instance")
		entry.lastErrorAt = time.Now()
		entry.stateMu.Unlock()
		return entry.lastError
	}

	// CAS: StateDiscovered → StateActivating
	entry.stateMu.Lock()
	if entry.State != StateDiscovered {
		entry.stateMu.Unlock()
		return nil // already activating/active, skip
	}
	entry.State = StateActivating
	entry.stateMu.Unlock()

	// Apply activation timeout from manifest
	timeout := entry.Manifest.Timeout
	if timeout <= 0 {
		timeout = DefaultPluginTimeout
	}

	// Run activation in a goroutine with timeout
	type activateResult struct {
		err error
	}
	done := make(chan activateResult, 1)

	go func() {
		var activateErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					activateErr = &ErrPluginActivationFailed{PluginID: entry.Manifest.ID, Err: fmt.Errorf("panic: %v", r)}
				}
			}()
			activateErr = entry.Plugin.Activate(entry.Context)
		}()
		done <- activateResult{err: activateErr}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case result := <-done:
		if result.err != nil {
			// Wrap in ErrPluginActivationFailed (avoid double-wrapping)
			var actErr *ErrPluginActivationFailed
			if !errors.As(result.err, &actErr) {
				result.err = &ErrPluginActivationFailed{PluginID: entry.Manifest.ID, Err: result.err}
			}
			entry.stateMu.Lock()
			entry.State = StateError
			entry.lastError = result.err
			entry.lastErrorAt = time.Now()
			entry.stateMu.Unlock()
			pm.notifyEvent(PluginEventError, entry.Manifest.ID, result.err, map[string]any{"phase": "activate"})
			pm.notifyPluginError(entry, "activate", result.err)
			pm.audit(entry.Manifest.ID, AuditActivate, map[string]any{"state": "error"}, result.err)
			return result.err
		}

		// CAS: only set Active if still in Activating state
		entry.stateMu.Lock()
		if entry.State == StateActivating {
			entry.State = StateActive
			entry.retryCount = 0
			entry.lastError = nil
		}
		entry.stateMu.Unlock()
		pm.notifyEvent(PluginEventActivated, entry.Manifest.ID, nil, nil)
		log.WithField("plugin", entry.Manifest.ID).Info("Plugin activated")
		pm.audit(entry.Manifest.ID, AuditActivate, map[string]any{"state": "active"}, nil)
		return nil

	case <-timer.C:
		// Timeout — set error state; the goroutine may still be running
		// but will find state != StateActivating and not overwrite.
		timeoutErr := &ErrPluginActivationFailed{PluginID: entry.Manifest.ID, Err: fmt.Errorf("timed out after %v", timeout)}
		entry.stateMu.Lock()
		if entry.State == StateActivating {
			entry.State = StateError
			entry.lastError = timeoutErr
			entry.lastErrorAt = time.Now()
		}
		entry.stateMu.Unlock()
		pm.notifyEvent(PluginEventError, entry.Manifest.ID, timeoutErr, map[string]any{"phase": "activate", "timeout": true})
		pm.notifyPluginError(entry, "activate", timeoutErr)
		pm.audit(entry.Manifest.ID, AuditActivate, map[string]any{"state": "timeout"}, timeoutErr)
		return timeoutErr
	}
}

// ---------------------------------------------------------------------------
// Deactivation
// ---------------------------------------------------------------------------

// DeactivateAll deactivates all active plugins. Called on shutdown.
func (pm *PluginManager) DeactivateAll(ctx context.Context) {
	// Stop auto-retry goroutine
	pm.retryMu.Lock()
	if pm.retryCancel != nil {
		pm.retryCancel()
		pm.retryCancel = nil
	}
	pm.autoRetry = false
	pm.retryMu.Unlock()

	pm.mu.RLock()
	entries := make([]*PluginEntry, 0, len(pm.entries))
	if len(pm.activationOrder) > 0 {
		// Reverse order: dependents before dependencies
		for i := len(pm.activationOrder) - 1; i >= 0; i-- {
			id := pm.activationOrder[i]
			if e, ok := pm.entries[id]; ok {
				e.stateMu.Lock()
				if e.State == StateActive {
					e.stateMu.Unlock()
					entries = append(entries, e)
				} else {
					e.stateMu.Unlock()
				}
			}
		}
	} else {
		for _, e := range pm.entries {
			e.stateMu.Lock()
			if e.State == StateActive {
				e.stateMu.Unlock()
				entries = append(entries, e)
			} else {
				e.stateMu.Unlock()
			}
		}
	}
	pm.mu.RUnlock()

	for _, entry := range entries {
		entry.stateMu.Lock()
		entry.State = StateDeactivating
		entry.stateMu.Unlock()
		if err := entry.Plugin.Deactivate(entry.Context); err != nil {
			pm.notifyEvent(PluginEventError, entry.Manifest.ID, err, map[string]any{"phase": "deactivate"})
			log.WithField("plugin", entry.Manifest.ID).Warn("Deactivation error: ", err)
			pm.audit(entry.Manifest.ID, AuditDeactivate, nil, err)
		}
		// Release any OnConfigChanged subscriptions registered by the deactivating
		// plugin context — otherwise the callback outlives the plugin and fires on
		// config changes after teardown.
		if entry.Context != nil {
			entry.Context.cleanupConfigSubscriptions()
		}
		entry.stateMu.Lock()
		entry.State = StateInactive
		entry.stateMu.Unlock()
		pm.notifyEvent(PluginEventDeactivated, entry.Manifest.ID, nil, nil)
		log.WithField("plugin", entry.Manifest.ID).Info("Plugin deactivated")
		pm.audit(entry.Manifest.ID, AuditDeactivate, nil, nil)
	}
}

// ---------------------------------------------------------------------------
// Enable / Disable (single plugin)
// ---------------------------------------------------------------------------

// SetPluginEnabled enables or disables a single plugin at runtime. Disabling
// deactivates the plugin but KEEPS its entry and on-disk directory, so it stays
// visible in ListPlugins (state=inactive) and can be re-enabled later. Enabling
// re-activates an inactive/discovered/error plugin.
//
// The disabled flag is ALSO reflected in pm.disabled so that a subsequent
// ReloadAll/Discover (triggered by e.g. installing another plugin) skips the
// plugin rather than silently reactivating it.
func (pm *PluginManager) SetPluginEnabled(ctx context.Context, pluginID string, enabled bool) error {
	entry, ok := pm.GetPlugin(pluginID)
	if !ok {
		return fmt.Errorf("%w: %s", ErrPluginNotFound, pluginID)
	}

	// Reflect the enabled/disabled state in pm.disabled so Discover/ReloadAll
	// honours it (otherwise a disabled plugin gets reactivated on next reload).
	pm.mu.Lock()
	if enabled {
		delete(pm.disabled, pluginID)
	} else {
		pm.disabled[pluginID] = true
	}
	pm.mu.Unlock()

	if enabled {
		return pm.enableEntry(ctx, entry)
	}
	return pm.disableEntry(entry)
}

// disableEntry deactivates an active plugin, leaving it in StateInactive (entry
// and directory kept). Idempotent for already-inactive plugins.
func (pm *PluginManager) disableEntry(entry *PluginEntry) error {
	entry.stateMu.Lock()
	isActive := entry.State == StateActive
	if isActive {
		entry.State = StateDeactivating
	}
	entry.stateMu.Unlock()

	if !isActive {
		return nil
	}

	if entry.Plugin != nil {
		if err := entry.Plugin.Deactivate(entry.Context); err != nil {
			pm.notifyEvent(PluginEventError, entry.Manifest.ID, err, map[string]any{"phase": "deactivate"})
			log.WithField("plugin", entry.Manifest.ID).Warn("Deactivation error: ", err)
			pm.audit(entry.Manifest.ID, AuditDeactivate, nil, err)
			// Deactivate failed — the subprocess may still be running, so marking
			// StateInactive would leak it on the next enable (a new process is
			// spawned while the old one lingers). Mark StateError and return early
			// to avoid the second, error-free audit below.
			entry.stateMu.Lock()
			entry.State = StateError
			entry.lastError = err
			entry.lastErrorAt = time.Now()
			entry.stateMu.Unlock()
			return err
		}
		// Release OnConfigChanged subscriptions before marking inactive.
		if entry.Context != nil {
			entry.Context.cleanupConfigSubscriptions()
		}
	}
	entry.stateMu.Lock()
	entry.State = StateInactive
	entry.stateMu.Unlock()
	pm.notifyEvent(PluginEventDeactivated, entry.Manifest.ID, nil, nil)
	log.WithField("plugin", entry.Manifest.ID).Info("Plugin disabled")
	pm.audit(entry.Manifest.ID, AuditDeactivate, nil, nil)
	return nil
}

// enableEntry resets a non-active plugin to StateDiscovered and re-activates it.
func (pm *PluginManager) enableEntry(ctx context.Context, entry *PluginEntry) error {
	entry.stateMu.Lock()
	if entry.State == StateActive {
		entry.stateMu.Unlock()
		return nil
	}
	entry.State = StateDiscovered
	entry.stateMu.Unlock()

	if err := pm.activate(ctx, entry); err != nil {
		return err
	}
	log.WithField("plugin", entry.Manifest.ID).Info("Plugin enabled")
	return nil
}

// ---------------------------------------------------------------------------
// Query
// ---------------------------------------------------------------------------

// GetPlugin returns a plugin entry by ID.
func (pm *PluginManager) GetPlugin(id string) (*PluginEntry, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	e, ok := pm.entries[id]
	return e, ok
}

// CallPluginRPC sends an RPC to an active stdio plugin process by plugin ID.
// Unlike ChannelPluginCall (which routes via the channel provider name), this
// routes directly to the plugin's own process — used by web_plugin_rpc so
// frontend views can call into any stdio plugin without a channel declaration.
// Returns the raw JSON result string as opaque bytes.
func (pm *PluginManager) CallPluginRPC(ctx context.Context, pluginID, method string, params json.RawMessage) (json.RawMessage, error) {
	entry, ok := pm.GetPlugin(pluginID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrPluginNotFound, pluginID)
	}
	if entry.State != StateActive {
		return nil, fmt.Errorf("plugin %s not active (state=%s)", pluginID, entry.State)
	}
	sp, ok := entry.Plugin.(*stdioPlugin)
	if !ok || sp.process == nil {
		return nil, fmt.Errorf("plugin %s is not a stdio plugin (or process not started)", pluginID)
	}
	req := &PluginRequest{
		Method: "web_plugin_rpc",
		Params: map[string]any{
			"method": method,
			"params": params,
		},
	}
	resp, err := sp.process.Call(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("plugin %s: %s", pluginID, resp.Error)
	}
	return json.RawMessage(resp.Result), nil
}

// ListPlugins returns all loaded plugin entries in deterministic order (by ID).
func (pm *PluginManager) ListPlugins() []*PluginEntry {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	result := make([]*PluginEntry, 0, len(pm.entries))
	for _, e := range pm.entries {
		result = append(result, e)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Manifest.ID < result[j].Manifest.ID
	})
	return result
}

// GetOverlayProvider looks up an overlay provider by plugin ID and overlay ID.
// Returns the provider and true if found, or nil and false otherwise.
func (pm *PluginManager) GetOverlayProvider(pluginID, overlayID string) (OverlayProvider, bool) {
	entry, ok := pm.GetPlugin(pluginID)
	if !ok || entry.Context == nil || entry.State != StateActive {
		return nil, false
	}
	overlays := entry.Context.GetOverlays()
	provider, ok := overlays[overlayID]
	return provider, ok
}

// ActiveCount returns the number of currently active plugins.
func (pm *PluginManager) ActiveCount() int {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	count := 0
	for _, e := range pm.entries {
		if e.State == StateActive {
			count++
		}
	}
	return count
}

// ---------------------------------------------------------------------------
// Manual Registration (for Go native plugins compiled into the binary)
// ---------------------------------------------------------------------------

// Register directly registers a native Go Plugin instance.
// This is for plugins that are compiled into the xbot binary (built-in plugins).
// The plugin must already have its manifest populated.
func (pm *PluginManager) Register(p Plugin) error {
	m := p.Manifest()
	if m.ID == "" {
		return fmt.Errorf("plugin manifest ID is empty")
	}

	pm.mu.Lock()
	defer pm.mu.Unlock()

	if _, exists := pm.entries[m.ID]; exists {
		return fmt.Errorf("%w: %s", ErrPluginAlreadyRegistered, m.ID)
	}

	pluginDir := filepath.Join(pm.xbotHome, "plugins", m.ID)
	entry := pm.newEntry(&m, pluginDir, p)

	pm.entries[m.ID] = entry
	log.WithField("plugin", m.ID).Info("Native plugin registered")
	return nil
}

// RegisterAndActivate registers a plugin and immediately activates it.
// This is a convenience method that combines Register() and activate().
func (pm *PluginManager) RegisterAndActivate(ctx context.Context, p Plugin) error {
	if err := pm.Register(p); err != nil {
		return err
	}

	m := p.Manifest()
	pm.mu.RLock()
	entry, ok := pm.entries[m.ID]
	pm.mu.RUnlock()

	if !ok {
		return fmt.Errorf("%w: %s (after registration)", ErrPluginNotFound, m.ID)
	}

	return pm.activate(ctx, entry)
}

// IsPluginActive returns true if the plugin with the given ID is currently active.
func (pm *PluginManager) IsPluginActive(id string) bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	entry, ok := pm.entries[id]
	if !ok {
		return false
	}
	entry.stateMu.Lock()
	defer entry.stateMu.Unlock()
	return entry.State == StateActive
}

// ---------------------------------------------------------------------------
// Hot Reload
// ---------------------------------------------------------------------------

// Reload unloads and reloads a single plugin by ID.
// The plugin's directory is re-scanned (not a full Discover).
// The manager's write lock is held for the entire operation.
func (pm *PluginManager) Reload(ctx context.Context, pluginID string) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	entry, ok := pm.entries[pluginID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrPluginNotFound, pluginID)
	}

	// Deactivate if active
	entry.stateMu.Lock()
	isActive := entry.State == StateActive
	if isActive {
		entry.State = StateDeactivating
	}
	entry.stateMu.Unlock()
	if isActive {
		if entry.Plugin != nil {
			if err := entry.Plugin.Deactivate(entry.Context); err != nil {
				log.WithField("plugin", pluginID).Warn("Deactivation error during reload: ", err)
			}
		}
		entry.stateMu.Lock()
		entry.State = StateInactive
		entry.stateMu.Unlock()
	}

	// Release OnConfigChanged subscriptions before dropping the old context.
	if entry.Context != nil {
		entry.Context.cleanupConfigSubscriptions()
	}

	// Delete old entry
	delete(pm.entries, pluginID)

	// Unregister widgets from old plugin before re-creating.
	pm.widgetRegistry.UnregisterAll(pluginID)

	// Re-scan only this plugin's directory
	dirs := DefaultPluginDirs(pm.xbotHome)
	dirs = append(dirs, pm.extraDirs...)
	pluginDir := pm.findPluginDir(dirs, pluginID)

	m, err := LoadManifest(pluginDir)
	if err != nil {
		pm.notifyEvent(PluginEventError, pluginID, err, map[string]any{"phase": "reload", "step": "manifest"})
		return fmt.Errorf("reload %s: failed to load manifest: %w", pluginID, err)
	}

	storage, err2 := NewFileStorage(pluginDir)
	if err2 != nil {
		log.WithField("plugin", m.ID).Warn("Failed to create storage on reload: ", err2)
		storage = &noopStorage{}
	}

	pm.configStore.InvalidateCache(pluginID)

	newEntry := &PluginEntry{
		Manifest: m,
		State:    StateDiscovered,
		Dir:      pluginDir,
		Context:  newPluginContext(m, storage, newPluginLogger(m.ID, pm.logMgr), pm.bus, pm.configStore, pm),
	}

	newEntry.Context.SetWidgetRegistry(pm.widgetRegistry)

	if pm.runtimeFactory != nil {
		plugin, err3 := pm.runtimeFactory.Create(m, pluginDir)
		if err3 != nil {
			log.WithField("plugin", m.ID).Warn("Failed to create runtime on reload: ", err3)
			newEntry.State = StateError
			pm.entries[m.ID] = newEntry
			pm.notifyEvent(PluginEventError, m.ID, err3, map[string]any{"phase": "reload", "step": "runtime"})
			return fmt.Errorf("reload %s: failed to create runtime: %w", m.ID, err3)
		}
		newEntry.Plugin = plugin
	}

	pm.entries[m.ID] = newEntry

	// Activate if has onStart event
	if hasActivationEvent(m, "onStart") {
		if err4 := pm.activate(ctx, newEntry); err4 != nil {
			pm.notifyEvent(PluginEventError, m.ID, err4, map[string]any{"phase": "reload", "step": "activate"})
			return fmt.Errorf("reload %s: activation failed: %w", m.ID, err4)
		}
	}

	pm.notifyEvent(PluginEventReloaded, m.ID, nil, nil)
	log.WithField("plugin", m.ID).Info("Plugin reloaded")
	pm.audit(m.ID, AuditReload, nil, nil)
	return nil
}

// ReloadAll deactivates all plugins, clears entries, re-discovers, and re-activates.
func (pm *PluginManager) ReloadAll(ctx context.Context) error {
	// Suppress widget push during reload to avoid flooding WebSocket sendCh
	defer pm.widgetRegistry.SuppressUpdates()()
	pm.DeactivateAll(ctx)

	// Collect plugin IDs before clearing entries so we can unregister widgets.
	pm.mu.RLock()
	oldIDs := make([]string, 0, len(pm.entries))
	for id := range pm.entries {
		oldIDs = append(oldIDs, id)
	}
	pm.mu.RUnlock()

	// Unregister all widgets from old plugins before re-discovery.
	for _, id := range oldIDs {
		pm.widgetRegistry.UnregisterAll(id)
	}

	pm.mu.Lock()
	pm.entries = make(map[string]*PluginEntry)
	pm.mu.Unlock()

	if _, err := pm.Discover(ctx); err != nil {
		return fmt.Errorf("reload all: discover failed: %w", err)
	}

	if err := pm.ActivateAll(ctx); err != nil {
		return err
	}

	// ⛔ 2026-10-26：ReloadAll 原来**没有**重新 wire channel provider。
	// 后果：`config reload_plugins` 之后插件进程确实换了新二进制（日志有
	// "Plugin activated"），但 channel 注册表里仍是**上一个插件进程**注册的
	// provider —— 于是 UI 的渠道配置面板继续显示旧插件的 config_schema
	// （实测：官方 QQ 版装好了，面板里还是 OneBot 的
	//  ws_url / reverse_listen / reverse_path / access_token）。
	// ActivateAll 只负责起进程，provider 必须再 wire 一次才能进注册表。
	WireChannelProviders(pm)

	// Notify reload listeners asynchronously to avoid blocking the RPC handler
	// (listeners may push widget updates via WebSocket which can be slow).
	pm.onReloadMu.Lock()
	cbs := make([]func(), len(pm.onReloadCallbacks))
	copy(cbs, pm.onReloadCallbacks)
	pm.onReloadMu.Unlock()
	if len(cbs) > 0 {
		go func() {
			for _, cb := range cbs {
				cb()
			}
		}()
	}

	return nil
}

// OnReload registers a callback invoked after ReloadAll completes.
func (pm *PluginManager) OnReload(cb func()) {
	pm.onReloadMu.Lock()
	defer pm.onReloadMu.Unlock()
	pm.onReloadCallbacks = append(pm.onReloadCallbacks, cb)
}

// ---------------------------------------------------------------------------
// Install & Uninstall
// ---------------------------------------------------------------------------

// InstallPlugin copies a plugin directory from source to the plugin install directory
// (~/.xbot/plugins/<id>/) and loads it into the manager.
// If a plugin with the same ID already exists, it returns an error (use Uninstall first).
//
// Note: The manager's write lock is held for the entire operation, including file copy.
// This prevents concurrent install of the same plugin ID. Installation is a low-frequency
// operation, so blocking other plugin operations during copy is acceptable.
func (pm *PluginManager) InstallPlugin(ctx context.Context, sourceDir string) (*PluginEntry, error) {
	// Step 1: Validate source directory — must contain a valid manifest
	manifest, err := LoadManifest(sourceDir)
	if err != nil {
		return nil, fmt.Errorf("install: invalid plugin at %s: %w", sourceDir, err)
	}

	pluginID := manifest.ID

	// Hold write lock for the entire install to prevent TOCTOU races
	pm.mu.Lock()
	defer pm.mu.Unlock()

	// Step 2: Check for existing plugin with same ID
	if _, exists := pm.entries[pluginID]; exists {
		return nil, fmt.Errorf("install: %w: %s (uninstall it first)", ErrPluginAlreadyRegistered, pluginID)
	}

	// Step 3: Determine target directory
	targetDir := filepath.Join(pm.xbotHome, "plugins", pluginID)

	// Step 4: Clean target and copy source
	if err := os.RemoveAll(targetDir); err != nil {
		log.WithField("dir", targetDir).Debug("Clean target dir (may not exist): ", err)
	}
	if err := os.MkdirAll(filepath.Dir(targetDir), 0o755); err != nil {
		return nil, fmt.Errorf("install: failed to create plugin directory: %w", err)
	}
	if err := copyDir(sourceDir, targetDir); err != nil {
		if rmErr := os.RemoveAll(targetDir); rmErr != nil {
			log.WithField("dir", targetDir).Warn("Failed to clean up target dir after copy failure: ", rmErr)
		}
		return nil, fmt.Errorf("install: failed to copy plugin files: %w", err)
	}

	// Step 5: Load manifest from the installed location (re-validate after copy)
	installedManifest, err := LoadManifest(targetDir)
	if err != nil {
		if rmErr := os.RemoveAll(targetDir); rmErr != nil {
			log.WithField("dir", targetDir).Warn("Failed to clean up target dir after manifest load failure: ", rmErr)
		}
		return nil, fmt.Errorf("install: failed to load manifest after copy: %w", err)
	}

	// Step 6: Create entry
	storage, storageErr := NewFileStorage(targetDir)
	if storageErr != nil {
		log.WithField("plugin", pluginID).Warn("Failed to create storage: ", storageErr)
		storage = &noopStorage{}
	}

	entry := &PluginEntry{
		Manifest: installedManifest,
		State:    StateDiscovered,
		Dir:      targetDir,
		Context:  newPluginContext(installedManifest, storage, newPluginLogger(pluginID, pm.logMgr), pm.bus, pm.configStore, pm),
	}
	entry.Context.SetWidgetRegistry(pm.widgetRegistry)

	if pm.runtimeFactory != nil {
		p, err3 := pm.runtimeFactory.Create(installedManifest, targetDir)
		if err3 != nil {
			log.WithField("plugin", pluginID).Warn("Failed to create runtime: ", err3)
			entry.State = StateError
			pm.entries[pluginID] = entry
			pm.notifyEvent(PluginEventError, pluginID, err3, map[string]any{"phase": "install", "step": "runtime"})
			pm.audit(pluginID, AuditInstall, nil, err3)
			return entry, fmt.Errorf("install: runtime creation failed: %w", err3)
		}
		entry.Plugin = p
	}

	pm.entries[pluginID] = entry

	// Step 7: Auto-activate if has onStart event
	if hasActivationEvent(installedManifest, "onStart") {
		// 依赖未安装则不允许激活：缺失依赖会让插件停在 discovered 状态，
		// 不进入 activate，并返回明确错误。
		if missing := pm.findMissingDeps(installedManifest); len(missing) > 0 {
			err := &ErrMissingDependency{PluginID: pluginID, Missing: missing[0]}
			entry.stateMu.Lock()
			entry.State = StateError
			entry.lastError = err
			entry.lastErrorAt = time.Now()
			entry.stateMu.Unlock()
			pm.notifyEvent(PluginEventError, pluginID, err, map[string]any{"phase": "install", "step": "dependencies", "missing": missing})
			pm.audit(pluginID, AuditInstall, map[string]any{"missing_deps": missing}, err)
			return entry, fmt.Errorf("install: %w", err)
		}
		if err4 := pm.activate(ctx, entry); err4 != nil {
			return entry, fmt.Errorf("install: activation failed: %w", err4)
		}
	}

	pm.notifyEvent(PluginEventInstalled, pluginID, nil, map[string]any{"dir": targetDir})
	log.WithField("plugin", pluginID).WithField("dir", targetDir).Info("Plugin installed")
	pm.audit(pluginID, AuditInstall, map[string]any{"dir": targetDir}, nil)
	return entry, nil
}

// InstallPluginFromZip extracts a single-plugin zip (containing plugin.json) and
// installs it. The zip may either have plugin.json at its root, or wrap the
// plugin in a single top-level directory (both are auto-detected). After
// extraction the temp dir is removed; InstallPlugin copies the plugin into
// ~/.xbot/plugins/<id>/ and applies the same dependency validation + activation.
func (pm *PluginManager) InstallPluginFromZip(ctx context.Context, zipPath string) (*PluginEntry, error) {
	tmpDir, err := os.MkdirTemp("", "xbot-plugin-*")
	if err != nil {
		return nil, fmt.Errorf("plugin zip: create temp dir: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
			log.WithField("dir", tmpDir).Warn("Failed to clean up temp plugin dir: ", rmErr)
		}
	}()

	if err := extractZip(zipPath, tmpDir); err != nil {
		return nil, fmt.Errorf("plugin zip: %w", err)
	}

	pluginDir, err := locatePluginDir(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("plugin zip: %w", err)
	}

	return pm.InstallPlugin(ctx, pluginDir)
}

// extractZip safely extracts a zip archive into destDir, guarding against zip
// slip (paths escaping destDir) and zip bombs (unbounded file count / size).
func extractZip(zipPath, destDir string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	defer func() { _ = r.Close() }()

	// zip bomb guard: limit file count, per-file, and total decompressed size.
	// The upload path already caps the compressed archive at 32 MiB, but a
	// high-ratio zip bomb inflates to TBs on extraction.
	const (
		maxExtractFileCount = 2000
		maxExtractFileSize  = 100 << 20 // 100 MiB per file
		maxExtractTotalSize = 500 << 20 // 500 MiB total across archive
	)
	if len(r.File) > maxExtractFileCount {
		return fmt.Errorf("zip contains too many files: %d (max %d)", len(r.File), maxExtractFileCount)
	}

	var totalExtracted int64
	destRoot := filepath.Clean(destDir) + string(os.PathSeparator)
	for _, f := range r.File {
		destPath := filepath.Join(destDir, f.Name)
		if !strings.HasPrefix(filepath.Clean(destPath), destRoot) {
			return fmt.Errorf("zip slip detected: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(destPath, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		if err := extractZipFile(f, destPath, &totalExtracted, maxExtractFileSize, maxExtractTotalSize); err != nil {
			return err
		}
	}
	return nil
}

func extractZipFile(f *zip.File, destPath string, totalExtracted *int64, maxFileSize, maxTotalSize int64) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	out, err := os.Create(destPath)
	if err != nil {
		return err
	}

	remainingTotal := maxTotalSize - *totalExtracted
	if remainingTotal <= 0 {
		_ = out.Close()
		return fmt.Errorf("zip exceeds max total decompressed size %d", maxTotalSize)
	}
	limit := maxFileSize
	if remainingTotal < limit {
		limit = remainingTotal
	}
	n, err := io.Copy(out, io.LimitReader(rc, limit))
	if err != nil {
		_ = out.Close()
		return err
	}
	*totalExtracted += n
	// Detect truncation using CopyN(..., 1) instead of unbounded io.Copy(Discard)
	// so a zip bomb cannot exhaust CPU decompressing gigabytes.
	if extra, _ := io.CopyN(io.Discard, rc, 1); extra > 0 {
		_ = out.Close()
		if *totalExtracted >= maxTotalSize {
			return fmt.Errorf("zip exceeds max total decompressed size %d", maxTotalSize)
		}
		return fmt.Errorf("file %s exceeds max decompressed size %d", f.Name, maxFileSize)
	}
	return out.Close()
}

// markPluginError marks an active plugin entry as StateError after a runtime
// failure (e.g. a timed-out or cancelled stdio plugin process that was killed).
func (pm *PluginManager) markPluginError(pluginID string, err error) {
	if pm == nil || pluginID == "" {
		return
	}
	pm.mu.RLock()
	entry, ok := pm.entries[pluginID]
	pm.mu.RUnlock()
	if !ok || entry == nil {
		return
	}
	entry.stateMu.Lock()
	if entry.State == StateActive {
		entry.State = StateError
		entry.lastError = err
		entry.lastErrorAt = time.Now()
	}
	entry.stateMu.Unlock()
}

// locatePluginDir finds the directory containing plugin.json inside a freshly
// extracted zip. It accepts plugin.json at the extraction root, or wrapped in a
// single first-level subdirectory.
func locatePluginDir(root string) (string, error) {
	if _, err := os.Stat(filepath.Join(root, "plugin.json")); err == nil {
		return root, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("read extraction dir: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		candidate := filepath.Join(root, e.Name())
		if _, err := os.Stat(filepath.Join(candidate, "plugin.json")); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no plugin.json found in zip (root or first-level directory)")
}

// UninstallPlugin deactivates (if active), removes the plugin entry from the manager,
// and deletes the plugin directory from disk.
// Only plugin directories under xbotHome are deleted; registered native plugins
// are only removed from the manager.
func (pm *PluginManager) UninstallPlugin(ctx context.Context, pluginID string) error {
	pm.mu.Lock()
	entry, exists := pm.entries[pluginID]
	if !exists {
		pm.mu.Unlock()
		return fmt.Errorf("uninstall: %w: %s", ErrPluginNotFound, pluginID)
	}
	pluginDir := entry.Dir

	// Deactivate if active (under write lock)
	if entry.State == StateActive && entry.Plugin != nil {
		entry.stateMu.Lock()
		entry.State = StateDeactivating
		entry.stateMu.Unlock()
		if err := entry.Plugin.Deactivate(entry.Context); err != nil {
			log.WithField("plugin", pluginID).Warn("Deactivation error during uninstall: ", err)
		}
		entry.stateMu.Lock()
		entry.State = StateInactive
		entry.stateMu.Unlock()
	}

	// Remove from entries map
	delete(pm.entries, pluginID)
	delete(pm.disabled, pluginID)
	pm.notifyEvent(PluginEventUninstalled, pluginID, nil, map[string]any{"dir": pluginDir})
	pm.audit(pluginID, AuditUninstall, map[string]any{"dir": pluginDir}, nil)
	pm.mu.Unlock()

	// Delete directory from disk (outside lock — pure I/O)
	// Safety: only delete if directory is under xbotHome
	if pluginDir != "" {
		realDir, err1 := filepath.EvalSymlinks(pluginDir)
		if err1 != nil {
			realDir = pluginDir
		}
		realHome, err2 := filepath.EvalSymlinks(pm.xbotHome)
		if err2 != nil {
			realHome = pm.xbotHome
		}
		realDir = filepath.Clean(realDir)
		realHome = filepath.Clean(realHome)
		if realDir != realHome && strings.HasPrefix(realDir, realHome+string(filepath.Separator)) {
			if err := os.RemoveAll(pluginDir); err != nil {
				log.WithField("plugin", pluginID).WithField("dir", pluginDir).
					Warn("Failed to remove plugin directory: ", err)
			}
		} else {
			log.WithField("plugin", pluginID).WithField("dir", pluginDir).
				Warn("Skipping directory removal: plugin directory is outside xbot home")
		}
	}

	log.WithField("plugin", pluginID).Info("Plugin uninstalled")
	return nil
}

// copyDir recursively copies a directory from src to dst.
func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		targetPath := filepath.Join(dst, relPath)
		if info.IsDir() {
			return os.MkdirAll(targetPath, info.Mode())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(targetPath, data, info.Mode())
	})
}

// ---------------------------------------------------------------------------
// Config Watch — periodic polling for plugin config changes
// ---------------------------------------------------------------------------

// configWatcher periodically checks the plugin config file for changes.
type configWatcher struct {
	mu          sync.Mutex
	pm          *PluginManager
	configPath  string
	lastModTime time.Time
	lastConfig  *configChangeState
	interval    time.Duration
}

// configChangeState captures the relevant config fields to detect changes.
type configChangeState struct {
	DisabledPlugins map[string]bool
}

// WatchConfig starts a background goroutine that periodically polls the config file
// for changes to plugins.disabled_plugins. When a change is detected, it applies the
// delta: newly disabled plugins are deactivated, newly enabled plugins are discovered
// and activated.
//
// Returns a stop channel that can be closed to stop watching.
// The caller should close the returned channel when shutting down.
func (pm *PluginManager) WatchConfig(configPath string, interval time.Duration) chan struct{} {
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}

	stop := make(chan struct{})

	w := &configWatcher{
		pm:         pm,
		configPath: configPath,
		interval:   interval,
	}

	// Initialize baseline
	if info, err := os.Stat(configPath); err == nil {
		w.lastModTime = info.ModTime()
	}
	w.lastConfig = w.readConfig()

	go w.loop(stop)

	return stop
}

func (w *configWatcher) loop(stop chan struct{}) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			w.check()
		}
	}
}

func (w *configWatcher) check() {
	w.mu.Lock()
	defer w.mu.Unlock()

	info, err := os.Stat(w.configPath)
	if err != nil {
		return
	}

	if info.ModTime().Equal(w.lastModTime) {
		return
	}
	w.lastModTime = info.ModTime()

	newState := w.readConfig()
	if newState == nil {
		return
	}

	w.applyDiff(w.lastConfig, newState)
	w.lastConfig = newState
}

func (w *configWatcher) readConfig() *configChangeState {
	data, err := os.ReadFile(w.configPath)
	if err != nil {
		return nil
	}

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}

	state := &configChangeState{DisabledPlugins: make(map[string]bool)}

	pluginsVal := raw["plugins"]
	if pluginsMap, ok := pluginsVal.(map[string]any); ok {
		if disabledVal, ok := pluginsMap["disabled_plugins"]; ok {
			if disabledList, ok := disabledVal.([]any); ok {
				for _, id := range disabledList {
					if idStr, ok := id.(string); ok {
						state.DisabledPlugins[idStr] = true
					}
				}
			}
		}
	}

	return state
}

func (w *configWatcher) applyDiff(old, new_ *configChangeState) {
	if old == nil {
		old = &configChangeState{DisabledPlugins: make(map[string]bool)}
	}
	if new_ == nil {
		return
	}

	pm := w.pm
	ctx := context.Background()

	// Find newly disabled plugins → deactivate them
	for id := range new_.DisabledPlugins {
		if !old.DisabledPlugins[id] {
			if entry, ok := pm.GetPlugin(id); ok {
				entry.stateMu.Lock()
				isActive := entry.State == StateActive
				entry.stateMu.Unlock()
				if isActive {
					if entry.Plugin != nil {
						entry.stateMu.Lock()
						entry.State = StateDeactivating
						entry.stateMu.Unlock()
						_ = entry.Plugin.Deactivate(entry.Context)
						entry.stateMu.Lock()
						entry.State = StateInactive
						entry.stateMu.Unlock()
						pm.notifyEvent(PluginEventDeactivated, id, nil, map[string]any{"reason": "config_change"})
						log.WithField("plugin", id).Info("Plugin deactivated by config change (newly disabled)")
					}
				}
			}
			// Also add to disabled set
			pm.mu.Lock()
			pm.disabled[id] = true
			pm.mu.Unlock()
		}
	}

	// Find newly enabled plugins (removed from disabled list) → discover & activate
	for id := range old.DisabledPlugins {
		if !new_.DisabledPlugins[id] {
			// Remove from disabled set
			pm.mu.Lock()
			delete(pm.disabled, id)
			pm.mu.Unlock()

			if entry, ok := pm.GetPlugin(id); ok {
				// Entry exists but inactive → just reactivate
				entry.stateMu.Lock()
				isInactive := entry.State == StateInactive
				entry.stateMu.Unlock()
				if isInactive && hasActivationEvent(entry.Manifest, "onStart") {
					if err := pm.activate(ctx, entry); err != nil {
						log.WithField("plugin", id).Warn("Failed to re-activate after config enable: ", err)
					}
				}
			} else {
				// Entry doesn't exist → discover from disk and activate
				if _, err := pm.Discover(ctx); err != nil {
					log.WithField("plugin", id).Warn("Failed to discover plugins after config enable: ", err)
				}
				if entry2, ok := pm.GetPlugin(id); ok && hasActivationEvent(entry2.Manifest, "onStart") {
					if err := pm.activate(ctx, entry2); err != nil {
						log.WithField("plugin", id).Warn("Failed to activate after config enable: ", err)
					}
				}
			}
			log.WithField("plugin", id).Info("Plugin enabled by config change")
		}
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// hasActivationEvent checks if a manifest includes the given activation event.
func hasActivationEvent(m *PluginManifest, event string) bool {
	for _, e := range m.ActivationEvents {
		if e == event {
			return true
		}
	}
	return false
}

// findMissingDeps returns the IDs of manifest dependencies that are not yet
// installed (absent from pm.entries). Caller must hold pm.mu (write lock).
// Installed means the dependency exists in entries — regardless of its current
// active/error state — because activation order is resolved separately.
func (pm *PluginManager) findMissingDeps(m *PluginManifest) []string {
	var missing []string
	for _, dep := range m.Dependencies {
		if _, ok := pm.entries[dep.ID]; !ok {
			missing = append(missing, dep.ID)
		}
	}
	return missing
}

// resolveActivationOrder computes the topological activation order from current entries.
func (pm *PluginManager) resolveActivationOrder() error {
	dr := NewDependencyResolver()
	for _, e := range pm.entries {
		dr.AddManifest(e.Manifest)
	}

	// Validate first — missing deps mark plugins as error
	if err := dr.Validate(); err != nil {
		var missing *ErrMissingDependency
		if errors.As(err, &missing) {
			if entry, exists := pm.entries[missing.PluginID]; exists {
				entry.stateMu.Lock()
				entry.State = StateError
				entry.lastError = err
				entry.lastErrorAt = time.Now()
				entry.stateMu.Unlock()
				log.WithField("plugin", missing.PluginID).
					WithField("missing", missing.Missing).
					Error("Plugin has missing dependency")
				pm.notifyEvent(PluginEventError, missing.PluginID, err, map[string]any{"phase": "dependency"})
			}
			// Don't fail discovery entirely — just mark the offending plugin as error
			// and re-resolve without it (it won't be in the order)
		}
	}

	order, err := dr.Resolve()
	if err != nil {
		return err
	}

	pm.activationOrder = order
	return nil
}

// ---------------------------------------------------------------------------
// Health Check
// ---------------------------------------------------------------------------

// HealthChecker is an optional interface that plugins can implement to report
// their health status. Plugins that don't implement this are assumed healthy.
type HealthChecker interface {
	HealthCheck(ctx context.Context) error
}

// HealthCheck performs a health check on all active plugins.
// Returns a map of plugin ID → error (nil means healthy).
// Plugins that don't implement HealthChecker are reported as healthy (nil error).
// WidgetRegistry returns the shared UI widget registry.
func (pm *PluginManager) WidgetRegistry() *WidgetRegistry {
	return pm.widgetRegistry
}

// RenderZoneForWorkDir renders widget content for a zone using the given workDir,
// without reading or updating global slot content. Each session sees its own
// per-workDir output — no cross-session contamination.
func (pm *PluginManager) RenderZoneForWorkDir(zone, workDir string) string {
	if workDir == "" {
		return pm.widgetRegistry.RenderZone(zone)
	}
	// Render directly from providers' per-workDir cache WITHOUT modifying
	// shared PluginContext. The script plugin checks its per-workDir outputs map.
	// If cache miss, runScript is called synchronously from RenderForWorkDir.
	return pm.widgetRegistry.RenderZoneForWorkDir(zone, workDir)
}

func (pm *PluginManager) WidgetInfoForWorkDir(workDir string) []WidgetInfo {
	return pm.widgetRegistry.WidgetInfo()
}

// GetToolHints returns the latest hint output from plugins that contribute
// to the "toolHint" zone. Called by the engine after PostToolUse hook fires.
// The hint is consumed (cleared) after reading to prevent stale content
// from being attached to unrelated tools.
func (pm *PluginManager) GetToolHints() string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for _, e := range pm.entries {
		e.stateMu.Lock()
		active := e.State == StateActive
		e.stateMu.Unlock()
		if !active {
			continue
		}
		if sp, ok := e.Plugin.(*scriptPlugin); ok && len(sp.syncWidgets) > 0 {
			sp.hintMu.Lock()
			content := sp.hintContent
			sp.hintContent = "" // consume: clear after reading
			sp.hintMu.Unlock()
			if content != "" {
				return content
			}
		}
	}
	return ""
}

func (pm *PluginManager) HealthCheck(ctx context.Context) map[string]error {
	pm.mu.RLock()
	entries := make([]*PluginEntry, 0, len(pm.entries))
	for _, e := range pm.entries {
		e.stateMu.Lock()
		if e.State == StateActive {
			e.stateMu.Unlock()
			entries = append(entries, e)
		} else {
			e.stateMu.Unlock()
		}
	}
	pm.mu.RUnlock()

	results := make(map[string]error)
	for _, entry := range entries {
		if hc, ok := entry.Plugin.(HealthChecker); ok {
			results[entry.Manifest.ID] = hc.HealthCheck(ctx)
		} else {
			results[entry.Manifest.ID] = nil
		}
	}
	return results
}

// ---------------------------------------------------------------------------
// Metrics
// ---------------------------------------------------------------------------

// PluginMetrics holds aggregate metrics about the plugin system.
type PluginMetrics struct {
	TotalPlugins   int   `json:"total_plugins"`
	ActivePlugins  int   `json:"active_plugins"`
	TotalTools     int   `json:"total_tools"`
	TotalHooks     int   `json:"total_hooks"`
	TotalEnrichers int   `json:"total_enrichers"`
	ToolCallCount  int64 `json:"tool_call_count"` // runtime cumulative tool executions
	HookCallCount  int64 `json:"hook_call_count"` // runtime cumulative hook dispatches
}

// Metrics returns aggregate metrics about the plugin system.
func (pm *PluginManager) Metrics() PluginMetrics {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	m := PluginMetrics{
		TotalPlugins: len(pm.entries),
	}

	for _, entry := range pm.entries {
		entry.stateMu.Lock()
		isActive := entry.State == StateActive
		entry.stateMu.Unlock()
		if isActive {
			m.ActivePlugins++
			if entry.Context != nil {
				m.TotalTools += len(entry.Context.GetTools())
				m.TotalHooks += len(entry.Context.GetHooks())
				m.TotalEnrichers += len(entry.Context.GetEnrichers())
				m.ToolCallCount += entry.Context.ToolCallCount()
				m.HookCallCount += entry.Context.HookCallCount()
			}
		}
	}
	return m
}

// noopStorage is a no-op storage used when storage creation fails.
type noopStorage struct{}

func (n *noopStorage) Get(key string) (string, bool) { return "", false }
func (n *noopStorage) Set(key, value string) error   { return nil }
func (n *noopStorage) Delete(key string) error       { return nil }
func (n *noopStorage) Keys() []string                { return nil }
func (n *noopStorage) Clear() error                  { return nil }

// ---------------------------------------------------------------------------
// String — human-readable status summary
// ---------------------------------------------------------------------------

// String returns a compact status summary of the plugin manager.
// Format: PluginManager{total=5, active=3, error=1, disabled=1}
func (pm *PluginManager) String() string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	var total, active, errCount, disabled int
	for _, e := range pm.entries {
		total++
		e.stateMu.Lock()
		st := e.State
		e.stateMu.Unlock()
		switch st {
		case StateActive:
			active++
		case StateError:
			errCount++
		}
	}
	for id := range pm.disabled {
		if _, exists := pm.entries[id]; !exists {
			disabled++
		}
	}

	return fmt.Sprintf("PluginManager{total=%d, active=%d, error=%d, disabled=%d}",
		total, active, errCount, disabled)
}

// SetRateLimiter sets the rate limiter for the plugin manager.
func (pm *PluginManager) SetRateLimiter(rl *PluginRateLimiter) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.rateLimiter = rl
}

// SetQuotaManager sets the quota manager for the plugin manager.
func (pm *PluginManager) SetQuotaManager(qm *PluginQuotaManager) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.quotaManager = qm
}

// RateLimiter returns the current rate limiter (may be nil).
func (pm *PluginManager) RateLimiter() *PluginRateLimiter {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.rateLimiter
}

// QuotaManager returns the current quota manager (may be nil).
func (pm *PluginManager) QuotaManager() *PluginQuotaManager {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.quotaManager
}

// SetRateLimit is a convenience method to set rate limit for a specific plugin.
func (pm *PluginManager) SetRateLimit(pluginID string, limit RateLimit) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.rateLimiter == nil {
		pm.rateLimiter = NewPluginRateLimiter(nil)
	}
	pm.rateLimiter.SetRateLimit(pluginID, limit)
}

// SetQuota is a convenience method to set quota for a specific plugin.
func (pm *PluginManager) SetQuota(pluginID string, quota PluginQuota) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.quotaManager == nil {
		pm.quotaManager = NewPluginQuotaManager(nil)
	}
	pm.quotaManager.SetQuota(pluginID, quota)
}

// ConfigStore returns the plugin configuration store.
func (pm *PluginManager) ConfigStore() *PluginConfigStore {
	return pm.configStore
}

// Close releases resources held by the PluginManager (audit log file, retry loop, log writers, etc.).
// It is safe to call multiple times.
func (pm *PluginManager) Close() {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	if pm.auditLog != nil {
		pm.auditLog.Close()
		pm.auditLog = nil
	}

	if pm.retryCancel != nil {
		pm.retryCancel()
		pm.retryCancel = nil
	}

	if pm.logMgr != nil {
		pm.logMgr.CloseAll()
		pm.logMgr = nil
	}
}

// WebActionHandlerForWidget returns the native plugin handler registered for a
// web UI widget (via PluginContext.RegisterWebActionHandler). It searches all
// active plugin contexts. Returns ok=false when no plugin registered a handler.
func (pm *PluginManager) WebActionHandlerForWidget(widgetID string) (WebActionHandler, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for _, entry := range pm.entries {
		if entry == nil || entry.Context == nil {
			continue
		}
		if h, ok := entry.Context.webActionHandler(widgetID); ok {
			return h, true
		}
	}
	return nil, false
}
