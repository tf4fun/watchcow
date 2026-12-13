package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"watchcow/internal/app"
	"watchcow/internal/fpkgen"
)

const (
	reconcileInterval   = 15 * time.Second
	eventReconnectDelay = 5 * time.Second
)

// ConfigProvider provides stored container configurations.
// Implemented by server.DashboardStorage.
type ConfigProvider interface {
	// GetByKey returns the stored config for a container key, or nil if not found.
	GetByKey(key string) *StoredConfig
	// GetCompatibleCandidates returns configs saved with legacy protocol-less keys.
	GetCompatibleCandidates(image string, identityPorts map[string]string, portOptions map[string][]string) []StoredConfigMatch
	// GetNamedCandidates returns configs owned by the same stable container name.
	GetNamedCandidates(containerName string) []StoredConfigMatch
	// GetDeletingConfigs returns durable dashboard uninstall intents.
	GetDeletingConfigs() []StoredConfigMatch
	// GetAllConfigs returns dashboard configs for applied-owner reconciliation.
	GetAllConfigs() []StoredConfigMatch
	// MarkApplied clears Pending only if the stored revision still matches.
	MarkApplied(key, revision string) error
	// MarkFailed records an asynchronous apply/delete failure.
	MarkFailed(key, revision, message string) error
	// CompleteDelete removes deleting configs after the fnOS package is gone.
	CompleteDelete(appName string) error
	// MigrateLegacy moves one uniquely-owned legacy config to its canonical key.
	MigrateLegacy(oldKey, newKey string) (*StoredConfig, error)
}

type StoredConfigMatch struct {
	Key    string
	Config *StoredConfig
}

type appInstaller interface {
	InstallLocal(appDir string, labels map[string]string) error
	Uninstall(appName string) error
	StartApp(appName string) error
	StopApp(appName string) error
	IsAppInstalled(appName string) bool
}

// StoredConfig represents a saved container configuration (from dashboard).
type StoredConfig struct {
	Key         string
	AppName     string
	DisplayName string
	Description string
	Version     string
	Maintainer  string
	Entries     []StoredEntry
	IconBase64  string
	Revision    string
	Pending     bool
	Deleting    bool
	LastError   string
}

// StoredEntry represents a saved entry configuration.
type StoredEntry struct {
	Name          string
	Title         string
	Protocol      string
	Port          string
	Path          string
	UIType        string
	AllUsers      bool
	FileTypes     []string
	NoDisplay     bool
	Redirect      string
	ForceExternal bool
	IconBase64    string
}

// AppOperation represents an operation to be processed serially
type AppOperation struct {
	Type            string // "install", "start", "stop", "destroy", "container_start"
	AppName         string
	AppDir          string
	ContainerID     string
	ContainerName   string
	Labels          map[string]string
	StoredConfig    *StoredConfig // Config from dashboard storage (if no labels)
	ConfigKey       string        // Canonical storage key for stale uninstall detection
	LabelRevision   string        // Desired label config captured when the operation was queued
	PreviousAppName string        // Last applied app from the other configuration source
	ForceReconcile  bool          // Rebuild even when dashboard content itself is not pending
	ResultCh        chan error
}

// Monitor watches Docker containers and manages fnOS app installation
type Monitor struct {
	cli            *client.Client
	apiNegotiation chan struct{}
	generator      *fpkgen.Generator
	installer      appInstaller
	configProvider ConfigProvider
	stopCh         chan struct{}
	stopOnce       sync.Once

	inventoryScanMu      sync.Mutex
	confirmRemovalsAfter time.Time // protected by inventoryScanMu
	lastListEmpty        bool
	eventSubscription    atomic.Uint64
	scannedSubscription  uint64 // protected by inventoryScanMu

	// Inspect results that cannot change for a container, shared by the
	// periodic scan and every dashboard/redirect request.
	detailsMu sync.Mutex
	details   map[string]containerDetails // full container ID -> details

	// Writes Docker events to the run log
	eventLogger dockerEventLogger

	// Track all container states
	containers sync.Map // map[containerID]*ContainerState

	// Package status for the lifecycle worker. HTTP reads Docker and dashboard storage.
	registry *app.Registry

	// Operation queue for serializing all state changes and appcenter-cli calls
	opQueue chan *AppOperation

	labelRevisionsMu   sync.Mutex
	labelRevisions     map[string]string // appName -> last successfully installed label revision
	labelOwners        map[string]string // containerName -> last successfully installed label app
	pendingUninstalls  map[string]bool   // appName -> durable orphan cleanup intent
	labelRevisionsPath string
	inventoryReady     atomic.Bool // the latest inventory may be used to infer removals

	// Consecutive failures and queued work, for the periodic check's backoff
	retries retryTracker

	// appcenter-cli list results used by the periodic check, cleared after
	// every operation so that an unchanged system costs no process spawns
	installedMu    sync.Mutex
	installedCache map[string]bool
}

const labelRevisionsFilename = "label-revisions.json"

type persistedMonitorState struct {
	LabelRevisions    map[string]string `json:"label_revisions"`
	LabelOwners       map[string]string `json:"label_owners"`
	PendingUninstalls map[string]bool   `json:"pending_uninstalls"`
}

// ContainerState tracks the state of a container
type ContainerState struct {
	ContainerID   string
	ContainerName string
	Image         string
	State         string // "running", "exited", etc.
	// Ports includes every published protocol for stable container identity.
	// WebPorts contains only TCP mappings usable by HTTP/HTTPS entries.
	Ports             map[string]string
	WebPorts          map[string]string
	PortsIncomplete   bool // A stopped container had dynamically assigned host ports.
	LegacyPortOptions map[string][]string
	Labels            map[string]string
	NetworkMode       string // e.g. "host", "bridge", "default"
	// watchcow-specific state
	AppName   string
	Installed bool
}

func cloneContainerState(state *ContainerState) *ContainerState {
	if state == nil {
		return nil
	}
	cloned := *state
	cloned.Ports = maps.Clone(state.Ports)
	cloned.WebPorts = maps.Clone(state.WebPorts)
	cloned.LegacyPortOptions = cloneStringSliceMap(state.LegacyPortOptions)
	cloned.Labels = maps.Clone(state.Labels)
	return &cloned
}

func cloneStringSliceMap(values map[string][]string) map[string][]string {
	cloned := make(map[string][]string, len(values))
	for key, items := range values {
		cloned[key] = append([]string(nil), items...)
	}
	return cloned
}

// updateContainerState publishes a new immutable snapshot without losing a
// concurrent event or worker update. create may be nil when the state must exist.
func (m *Monitor) updateContainerState(containerID string, create func() *ContainerState, update func(*ContainerState)) *ContainerState {
	for {
		value, exists := m.containers.Load(containerID)
		if !exists {
			if create == nil {
				return nil
			}
			state := create()
			update(state)
			actual, loaded := m.containers.LoadOrStore(containerID, state)
			if !loaded {
				return state
			}
			value = actual
		}

		current := value.(*ContainerState)
		next := cloneContainerState(current)
		update(next)
		if m.containers.CompareAndSwap(containerID, current, next) {
			return next
		}
	}
}

// NewMonitor creates a new Docker monitor
func NewMonitor() (*Monitor, error) {
	// Connect to Docker daemon
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("failed to create Docker client: %w", err)
	}

	// Create generator
	generator, err := fpkgen.NewGenerator()
	if err != nil {
		cli.Close()
		return nil, fmt.Errorf("failed to create generator: %w", err)
	}

	// Try to create installer (may fail if appcenter-cli not available)
	installer, err := fpkgen.NewInstaller()
	if err != nil {
		slog.Warn("未找到 appcenter-cli，仅生成应用安装包", "error", err)
		// Continue without installer - useful for development/testing
	} else {
		slog.Info("安装器就绪，将通过 appcenter-cli 自动安装应用")
	}

	labelRevisionsPath := defaultLabelRevisionsPath()
	persistedState, err := loadPersistedMonitorState(labelRevisionsPath)
	if err != nil {
		slog.Warn("读取标签版本记录失败，将重新同步已安装的标签应用", "path", labelRevisionsPath, "error", err)
		persistedState = newPersistedMonitorState()
	}

	return &Monitor{
		cli:            cli,
		apiNegotiation: newAPINegotiation(),
		generator:      generator,
		installer:      installer,
		stopCh:         make(chan struct{}),
		registry:       app.NewRegistry(),
		opQueue:        make(chan *AppOperation, 100),

		labelRevisions:     persistedState.LabelRevisions,
		labelOwners:        persistedState.LabelOwners,
		pendingUninstalls:  persistedState.PendingUninstalls,
		labelRevisionsPath: labelRevisionsPath,
	}, nil
}

func defaultLabelRevisionsPath() string {
	if pkgVar := os.Getenv("TRIM_PKGVAR"); pkgVar != "" {
		return filepath.Join(pkgVar, labelRevisionsFilename)
	}
	if pkgEtc := os.Getenv("TRIM_PKGETC"); pkgEtc != "" {
		return filepath.Join(pkgEtc, labelRevisionsFilename)
	}
	return filepath.Join("/tmp", "watchcow", labelRevisionsFilename)
}

func newPersistedMonitorState() persistedMonitorState {
	return persistedMonitorState{
		LabelRevisions:    make(map[string]string),
		LabelOwners:       make(map[string]string),
		PendingUninstalls: make(map[string]bool),
	}
}

func loadPersistedMonitorState(path string) (persistedMonitorState, error) {
	state := newPersistedMonitorState()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return state, nil
		}
		return state, err
	}
	var persisted persistedMonitorState
	if err := json.Unmarshal(data, &persisted); err == nil &&
		(persisted.LabelRevisions != nil || persisted.LabelOwners != nil || persisted.PendingUninstalls != nil) {
		if persisted.LabelRevisions != nil {
			state.LabelRevisions = persisted.LabelRevisions
		}
		if persisted.LabelOwners != nil {
			state.LabelOwners = persisted.LabelOwners
		}
		if persisted.PendingUninstalls != nil {
			state.PendingUninstalls = persisted.PendingUninstalls
		}
		return state, nil
	}

	// Compatibility with the first revision-only file format.
	if err := json.Unmarshal(data, &state.LabelRevisions); err != nil {
		return newPersistedMonitorState(), err
	}
	return state, nil
}

func loadLabelRevisions(path string) (map[string]string, error) {
	state, err := loadPersistedMonitorState(path)
	return state.LabelRevisions, err
}

func (m *Monitor) saveLabelRevisionsLocked() error {
	if m.labelRevisionsPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.labelRevisionsPath), 0755); err != nil {
		return err
	}
	data, err := json.Marshal(persistedMonitorState{
		LabelRevisions:    m.labelRevisions,
		LabelOwners:       m.labelOwners,
		PendingUninstalls: m.pendingUninstalls,
	})
	if err != nil {
		return err
	}
	tmpPath := m.labelRevisionsPath + ".tmp"
	file, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := file.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, m.labelRevisionsPath); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

func (m *Monitor) isLabelRevisionApplied(appName, revision string) bool {
	if appName == "" || revision == "" {
		return false
	}
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	return m.labelRevisions[appName] == revision
}

func (m *Monitor) markLabelRevisionApplied(appName, revision string) error {
	return m.markLabelRevisionAppliedForContainer(appName, revision, "")
}

func (m *Monitor) markLabelRevisionAppliedForContainer(appName, revision, containerName string) error {
	if appName == "" || revision == "" {
		return nil
	}
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	m.ensurePersistedStateLocked()
	previousRevisions := maps.Clone(m.labelRevisions)
	previousOwners := maps.Clone(m.labelOwners)
	previousUninstalls := maps.Clone(m.pendingUninstalls)
	m.labelRevisions[appName] = revision
	if containerName != "" {
		m.labelOwners[strings.TrimPrefix(containerName, "/")] = appName
	}
	delete(m.pendingUninstalls, appName)
	if err := m.saveLabelRevisionsLocked(); err != nil {
		m.labelRevisions = previousRevisions
		m.labelOwners = previousOwners
		m.pendingUninstalls = previousUninstalls
		return err
	}
	return nil
}

func (m *Monitor) clearLabelRevision(appName string) error {
	if appName == "" {
		return nil
	}
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	m.ensurePersistedStateLocked()
	found := false
	if _, ok := m.labelRevisions[appName]; ok {
		found = true
	}
	for _, ownedApp := range m.labelOwners {
		if ownedApp == appName {
			found = true
			break
		}
	}
	if !found && !m.pendingUninstalls[appName] {
		return nil
	}
	previousRevisions := maps.Clone(m.labelRevisions)
	previousOwners := maps.Clone(m.labelOwners)
	previousUninstalls := maps.Clone(m.pendingUninstalls)
	delete(m.labelRevisions, appName)
	delete(m.pendingUninstalls, appName)
	for containerName, ownedApp := range m.labelOwners {
		if ownedApp == appName {
			delete(m.labelOwners, containerName)
		}
	}
	if err := m.saveLabelRevisionsLocked(); err != nil {
		m.labelRevisions = previousRevisions
		m.labelOwners = previousOwners
		m.pendingUninstalls = previousUninstalls
		return err
	}
	return nil
}

func (m *Monitor) ensurePersistedStateLocked() {
	if m.labelRevisions == nil {
		m.labelRevisions = make(map[string]string)
	}
	if m.labelOwners == nil {
		m.labelOwners = make(map[string]string)
	}
	if m.pendingUninstalls == nil {
		m.pendingUninstalls = make(map[string]bool)
	}
}

func (m *Monitor) hasLabelRevision(appName string) bool {
	if appName == "" {
		return false
	}
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	return m.labelRevisions[appName] != ""
}

func (m *Monitor) appliedLabelAppForContainer(containerName string) string {
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	return m.labelOwners[strings.TrimPrefix(containerName, "/")]
}

func (m *Monitor) markPendingUninstall(appName string) error {
	if appName == "" {
		return nil
	}
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	m.ensurePersistedStateLocked()
	if m.pendingUninstalls[appName] {
		return nil
	}
	previous := maps.Clone(m.pendingUninstalls)
	m.pendingUninstalls[appName] = true
	if err := m.saveLabelRevisionsLocked(); err != nil {
		m.pendingUninstalls = previous
		return err
	}
	return nil
}

func (m *Monitor) pendingUninstallApps() []string {
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	apps := make([]string, 0, len(m.pendingUninstalls))
	for appName := range m.pendingUninstalls {
		apps = append(apps, appName)
	}
	sort.Strings(apps)
	return apps
}

func (m *Monitor) isPendingUninstall(appName string) bool {
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	return m.pendingUninstalls[appName]
}

func (m *Monitor) labelOwnerSnapshot() map[string]string {
	m.labelRevisionsMu.Lock()
	defer m.labelRevisionsMu.Unlock()
	return maps.Clone(m.labelOwners)
}

// SetConfigProvider sets the config provider for dashboard storage lookup.
func (m *Monitor) SetConfigProvider(provider ConfigProvider) {
	m.configProvider = provider
}

// TriggerInstall triggers app installation for a container using stored config.
// Called by dashboard after saving config.
// If app is already installed, it will be uninstalled first then reinstalled with new config.
func (m *Monitor) TriggerInstall(containerID string, storedConfig *StoredConfig) {
	// Saving a config is a fresh attempt.
	m.retries.reset(startRetryKey(containerID))
	// Get container state
	v, ok := m.containers.Load(containerID)
	if !ok {
		// The dashboard can see Docker before the first background scan.
		// The saved pending revision will be picked up by reconciliation.
		slog.Debug("等待后台扫描处理已保存的配置", "id", containerID)
		return
	}
	state := v.(*ContainerState)

	// Only trigger for running containers
	if state.State != "running" {
		slog.Debug("容器未运行，跳过触发安装", "id", containerID, "state", state.State)
		return
	}

	// If already installed, uninstall first then reinstall with new config
	if state.Installed && state.AppName != "" {
		slog.Info("配置已更新，正在重新安装应用", "container", state.ContainerName, "app", state.AppName)
		if !m.queueOperation(&AppOperation{
			Type:          "dashboard_reinstall",
			ContainerID:   containerID,
			ContainerName: state.ContainerName,
			AppName:       state.AppName,
			Labels:        maps.Clone(state.Labels),
			StoredConfig:  storedConfig,
		}) {
			m.recordDashboardFailure(storedConfig, fmt.Errorf("操作队列已满，请重试"))
		}
		return
	}

	slog.Info("正在从面板触发应用安装", "container", state.ContainerName)
	if !m.queueOperation(&AppOperation{
		Type:          "dashboard_install",
		ContainerID:   containerID,
		ContainerName: state.ContainerName,
		Labels:        maps.Clone(state.Labels),
		StoredConfig:  storedConfig,
	}) {
		m.recordDashboardFailure(storedConfig, fmt.Errorf("操作队列已满，请重试"))
	}
}

// GetContainerByKey finds a container by its key (image|ports).
func (m *Monitor) GetContainerByKey(key string) (containerID string, found bool) {
	m.containers.Range(func(k, v any) bool {
		state := v.(*ContainerState)
		if makeContainerKeyForName(state.Image, state.ContainerName, state.Ports) == key {
			containerID = state.ContainerID
			found = true
			return false
		}
		return true
	})
	if found {
		return
	}

	compatibleID := ""
	compatibleCount := 0
	unresolved := false
	m.containers.Range(func(k, v any) bool {
		state := v.(*ContainerState)
		if state.PortsIncomplete && IsUnnamedConfigForImage(key, state.Image) {
			unresolved = true
			return false
		}
		if MatchesCompatibleContainerKey(key, state.Image, state.Ports, state.LegacyPortOptions) {
			compatibleID = state.ContainerID
			compatibleCount++
		}
		return true
	})
	if compatibleCount == 1 && !unresolved {
		return compatibleID, true
	}
	return
}

// makeContainerKey creates a container key from image and ports.
func makeContainerKey(image string, ports map[string]string) string {
	return makeContainerKeyForName(image, "", ports)
}

func makeContainerKeyForName(image, containerName string, ports map[string]string) string {
	if containerName != "" {
		key := image + "|@" + strings.TrimPrefix(containerName, "/")
		if len(ports) == 0 {
			return key
		}
		return key + ";" + encodePortPairs(ports)
	}
	if len(ports) == 0 {
		return image + "|"
	}
	return image + "|" + encodePortPairs(ports)
}

func encodePortPairs(ports map[string]string) string {
	var portPairs []string
	for containerPort, hostPort := range ports {
		portPairs = append(portPairs, fmt.Sprintf("%s:%s", containerPort, hostPort))
	}
	sort.Strings(portPairs)

	return strings.Join(portPairs, ",")
}

// getStoredConfig looks up stored config for a container.
func (m *Monitor) getStoredConfig(image string, ports map[string]string) *StoredConfig {
	return m.getStoredConfigForPorts("", image, ports, legacyOptionsFromIdentity(ports))
}

func (m *Monitor) getStoredConfigForPorts(containerID, image string, ports map[string]string, portOptions map[string][]string) *StoredConfig {
	return m.lookupStoredConfigForPorts(containerID, image, ports, portOptions, lookupInventory)
}

func (m *Monitor) peekStoredConfigForPorts(containerID, image string, ports map[string]string, portOptions map[string][]string) *StoredConfig {
	return m.lookupStoredConfigForPorts(containerID, image, ports, portOptions, lookupReadOnly)
}

type configLookupMode uint8

const (
	lookupReadOnly configLookupMode = iota
	lookupInventory
	lookupStartEvent
)

func (m *Monitor) lookupStoredConfigForPorts(containerID, image string, ports map[string]string, portOptions map[string][]string, mode configLookupMode) *StoredConfig {
	if m.configProvider == nil {
		return nil
	}
	containerName := ""
	var portsIncomplete bool
	if value, ok := m.containers.Load(containerID); ok {
		state := value.(*ContainerState)
		containerName, portsIncomplete = state.ContainerName, state.PortsIncomplete
	}
	if mode == lookupStartEvent && containerName == "" {
		return nil
	}
	currentKey := makeContainerKeyForName(image, containerName, ports)
	if config := m.configProvider.GetByKey(currentKey); config != nil {
		return config
	}
	if containerName != "" {
		namedMatches := m.configProvider.GetNamedCandidates(containerName)
		if len(namedMatches) == 1 {
			if mode == lookupReadOnly {
				return namedMatches[0].Config
			}
			config, err := m.configProvider.MigrateLegacy(namedMatches[0].Key, currentKey)
			if err != nil {
				slog.Error("迁移按容器名的配置标识失败", "old_key", namedMatches[0].Key, "new_key", currentKey, "error", err)
				return nil
			}
			return config
		}
		if len(namedMatches) > 1 {
			return nil
		}
	}
	// A start event can arrive before the first successful scan or after
	// missed events. Only a full inventory can prove unique ownership of
	// an unnamed config or one saved under a different container name.
	if mode == lookupStartEvent || portsIncomplete {
		return nil
	}
	matches := m.configProvider.GetCompatibleCandidates(image, ports, portOptions)
	if len(matches) != 1 {
		return nil
	}
	if containerID != "" {
		ambiguous := false
		m.containers.Range(func(key, value any) bool {
			if key.(string) == containerID {
				return true
			}
			state := value.(*ContainerState)
			if (state.PortsIncomplete && IsUnnamedConfigForImage(matches[0].Key, state.Image)) || MatchesCompatibleContainerKey(matches[0].Key, state.Image, state.Ports, state.LegacyPortOptions) {
				ambiguous = true
				return false
			}
			return true
		})
		if ambiguous {
			return nil
		}
	}
	if mode == lookupInventory && matches[0].Key != currentKey {
		config, err := m.configProvider.MigrateLegacy(matches[0].Key, currentKey)
		if err != nil {
			slog.Error("迁移旧版配置标识失败", "old_key", matches[0].Key, "new_key", currentKey, "error", err)
			return nil
		}
		return config
	}
	return matches[0].Config
}

func legacyOptionsFromIdentity(ports map[string]string) map[string][]string {
	sets := make(map[string]map[string]bool)
	for key, hostPort := range ports {
		containerPort, _, _ := strings.Cut(key, "/")
		if sets[containerPort] == nil {
			sets[containerPort] = make(map[string]bool)
		}
		sets[containerPort][hostPort] = true
	}
	return sortedPortOptions(sets)
}

// MatchesCompatibleContainerKey reports whether an older or renamed storage
// key could represent the current published port bindings.
func MatchesCompatibleContainerKey(key, image string, identityPorts map[string]string, portOptions map[string][]string) bool {
	keyImage, encodedPorts, ok := strings.Cut(key, "|")
	if !ok || keyImage != image {
		return false
	}
	if encodedPorts == "" {
		return len(portOptions) == 0
	}
	if strings.HasPrefix(encodedPorts, "@") {
		_, qualifiedPorts, hasPorts := strings.Cut(encodedPorts, ";")
		if !hasPorts {
			return len(identityPorts) == 0
		}
		return qualifiedPorts == encodePortPairs(identityPorts)
	}
	if strings.Contains(encodedPorts, "/") {
		return encodedPorts == encodePortPairs(identityPorts)
	}

	pairs := strings.Split(encodedPorts, ",")
	if len(pairs) != len(portOptions) {
		return false
	}
	seen := make(map[string]bool, len(pairs))
	for _, pair := range pairs {
		containerPort, hostPort, ok := strings.Cut(pair, ":")
		if !ok || strings.Contains(containerPort, "/") || seen[containerPort] {
			return false
		}
		seen[containerPort] = true
		if !slicesContains(portOptions[containerPort], hostPort) {
			return false
		}
	}
	return true
}

func slicesContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

type labelConfigSnapshot struct {
	ContainerName string            `json:"container_name"`
	Image         string            `json:"image"`
	NetworkMode   string            `json:"network_mode"`
	WebPorts      map[string]string `json:"web_ports"`
	Labels        map[string]string `json:"labels"`
}

func labelConfigRevision(containerName, image, networkMode string, webPorts, labels map[string]string) string {
	if webPorts == nil {
		webPorts = map[string]string{}
	}
	return newLabelSnapshot(containerName, image, normalizeNetworkMode(networkMode), webPorts, labels).revision()
}

func newLabelSnapshot(containerName, image, networkMode string, webPorts, labels map[string]string) labelConfigSnapshot {
	watchcowLabels := make(map[string]string)
	for key, value := range labels {
		if strings.HasPrefix(key, "watchcow.") {
			watchcowLabels[key] = value
		}
	}
	return labelConfigSnapshot{
		ContainerName: strings.TrimPrefix(containerName, "/"),
		Image:         image,
		NetworkMode:   networkMode,
		WebPorts:      webPorts,
		Labels:        watchcowLabels,
	}
}

func (s labelConfigSnapshot) revision() string {
	payload, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:16])
}

// Older releases hashed Docker's raw network name and encoded absent ports as
// either null or {}. Only accept those representations of the same config.
func (m *Monitor) installedLabelRevisionMatches(appName string, op *AppOperation) bool {
	m.labelRevisionsMu.Lock()
	applied := m.labelRevisions[appName]
	m.labelRevisionsMu.Unlock()
	if applied == "" || applied == op.LabelRevision {
		return applied == op.LabelRevision
	}
	value, ok := m.containers.Load(op.ContainerID)
	if !ok {
		return false
	}
	state := value.(*ContainerState)
	if labelRevisionForState(state) != op.LabelRevision {
		return false
	}
	mode := normalizeNetworkMode(state.NetworkMode)
	ports := webPortsForState(state)
	snapshot := newLabelSnapshot(state.ContainerName, state.Image, mode, ports, state.Labels)
	modes := []string{mode}
	if mode == "bridge" {
		modes = append(modes, "default")
	}
	variants := []map[string]string{ports}
	if len(ports) == 0 {
		variants = []map[string]string{nil, {}}
	}
	for _, mode := range modes {
		snapshot.NetworkMode = mode
		for _, ports := range variants {
			snapshot.WebPorts = ports
			if snapshot.revision() == applied {
				return true
			}
		}
	}
	return false
}

func labelRevisionForState(state *ContainerState) string {
	if state == nil || !shouldInstall(state.Labels) {
		return ""
	}
	return labelConfigRevision(state.ContainerName, state.Image, state.NetworkMode, webPortsForState(state), state.Labels)
}

func (m *Monitor) isCurrentLabelRevision(containerID, revision string) bool {
	if revision == "" {
		return true
	}
	value, ok := m.containers.Load(containerID)
	if !ok {
		return false
	}
	return labelRevisionForState(value.(*ContainerState)) == revision
}

// runOperationWorker serializes app lifecycle and appcenter-cli operations.
func (m *Monitor) runOperationWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case op := <-m.opQueue:
			m.runOperation(ctx, op)
		}
	}
}

func (m *Monitor) runOperation(ctx context.Context, op *AppOperation) {
	defer func() {
		m.retries.end(operationRetryKey(op))
		m.clearInstalledCache()
	}()
	switch op.Type {
	case "container_start":
		m.processContainerStart(ctx, op)

	case "dashboard_install":
		m.processDashboardInstall(ctx, op)

	case "dashboard_reinstall":
		m.processDashboardReinstall(ctx, op)

	case "stop":
		m.processStop(op)

	case "destroy":
		m.processDestroy(op)

	case "dashboard_uninstall":
		m.processDashboardUninstall(op)

	case "orphan_uninstall":
		m.processOrphanUninstall(op)
	}
}

// cachedIsAppInstalled answers IsAppInstalled for the periodic check from a
// cache that lives until the next operation runs.
func (m *Monitor) cachedIsAppInstalled(appName string) bool {
	if m.installer == nil {
		return false
	}
	m.installedMu.Lock()
	if installed, ok := m.installedCache[appName]; ok {
		m.installedMu.Unlock()
		return installed
	}
	m.installedMu.Unlock()

	installed := m.installer.IsAppInstalled(appName)
	m.installedMu.Lock()
	if m.installedCache == nil {
		m.installedCache = make(map[string]bool)
	}
	m.installedCache[appName] = installed
	m.installedMu.Unlock()
	return installed
}

func (m *Monitor) clearInstalledCache() {
	m.installedMu.Lock()
	m.installedCache = nil
	m.installedMu.Unlock()
}

// processContainerStart handles container start - check if installed, start or generate
func (m *Monitor) processContainerStart(ctx context.Context, op *AppOperation) {
	m.processContainerStartWithMode(ctx, op, false)
}

func (m *Monitor) processContainerStartWithMode(ctx context.Context, op *AppOperation, forceInstall bool) {
	if op.StoredConfig != nil && op.StoredConfig.Deleting {
		slog.Info("面板配置待删除，跳过应用", "app", op.StoredConfig.AppName)
		return
	}
	if op.StoredConfig != nil && op.StoredConfig.LastError != "" && !op.StoredConfig.Pending {
		slog.Info("面板配置需要用户处理，跳过", "app", op.StoredConfig.AppName, "error", op.StoredConfig.LastError)
		return
	}
	if op.StoredConfig != nil && op.StoredConfig.Pending && !m.isCurrentPendingConfig(op.StoredConfig) {
		slog.Info("跳过过期的面板配置操作", "app", op.StoredConfig.AppName, "revision", op.StoredConfig.Revision)
		return
	}
	if op.StoredConfig != nil && !op.StoredConfig.Pending && !m.isCurrentStoredConfig(op.StoredConfig) {
		slog.Info("跳过过期的面板配置操作", "app", op.StoredConfig.AppName, "revision", op.StoredConfig.Revision)
		return
	}
	if op.StoredConfig == nil && op.LabelRevision != "" && !m.isCurrentLabelRevision(op.ContainerID, op.LabelRevision) {
		slog.Info("跳过过期的标签配置操作", "container", op.ContainerName, "revision", op.LabelRevision)
		return
	}

	// Determine app name based on config source
	var appName string
	if op.StoredConfig != nil {
		appName = op.StoredConfig.AppName
	} else {
		appName = getAppNameFromLabels(op.Labels, op.ContainerName)
		if m.labelAppHasMultipleOwners(op.ContainerID, appName) {
			m.operationFailed(startRetryKey(op.ContainerID), slog.LevelError, "多个容器使用同一个标签应用名，已跳过；请设置唯一的 watchcow.appname", nil, "app", appName, "container", op.ContainerName)
			return
		}
	}
	if !forceInstall {
		previousAppName := op.PreviousAppName
		if previousAppName == "" && op.StoredConfig != nil {
			previousAppName = m.appliedLabelAppForContainer(op.ContainerName)
		}
		if m.installer != nil && previousAppName != "" && previousAppName != appName && m.installer.IsAppInstalled(previousAppName) {
			op.PreviousAppName = previousAppName
			op.ForceReconcile = true
			m.processDashboardReinstall(ctx, op)
			return
		}
		if op.StoredConfig != nil && m.hasLabelRevision(appName) {
			op.PreviousAppName = appName
			op.ForceReconcile = true
			m.processDashboardReinstall(ctx, op)
			return
		}
	}

	// Check if already installed in fnOS
	if !forceInstall && m.installer != nil && m.installer.IsAppInstalled(appName) {
		if op.StoredConfig != nil && op.StoredConfig.Pending {
			op.AppName = appName
			m.processDashboardReinstall(ctx, op)
			return
		}
		if op.StoredConfig == nil && op.LabelRevision != "" && !m.installedLabelRevisionMatches(appName, op) {
			op.AppName = appName
			m.processDashboardReinstall(ctx, op)
			return
		}
		// Already installed, transfer ownership to this new container.
		// Clear the app association from any previous container so that when the
		// old container is later destroyed it does not uninstall the live app.
		m.clearAppOwnership(appName, op.ContainerID)
		slog.Info("应用已安装，正在启动", "app", appName)
		m.updateContainerState(op.ContainerID, nil, func(state *ContainerState) {
			state.AppName = appName
			state.Installed = true
		})
		m.registry.Register(&app.App{AppName: appName, Status: app.StatusInstalled})
		if op.StoredConfig != nil {
			if err := m.clearLabelRevision(appName); err != nil {
				slog.Error("转由面板配置接管后清除标签版本记录失败", "app", appName, "error", err)
			}
		} else {
			if op.LabelRevision != "" {
				if err := m.markLabelRevisionAppliedForContainer(appName, op.LabelRevision, op.ContainerName); err != nil {
					slog.Error("保存标签应用归属失败", "app", appName, "error", err)
				}
			}
		}
		if m.installer != nil {
			if err := m.installer.StartApp(appName); err != nil {
				m.operationFailed(startRetryKey(op.ContainerID), slog.LevelError, "启动 fnOS 应用失败", err, "app", appName)
				m.registry.UpdateStatus(appName, app.StatusStopped)
			} else {
				m.registry.UpdateStatus(appName, app.StatusRunning)
				m.operationSucceeded(startRetryKey(op.ContainerID), "app", appName)
			}
		}
		return
	}

	// Not installed, update state as pending
	m.updateContainerState(op.ContainerID, nil, func(state *ContainerState) {
		state.AppName = appName
		state.Installed = false
	})

	// Generate app package
	select {
	case <-ctx.Done():
		return
	case <-time.After(2 * time.Second):
	}

	info, err := m.inspectContainer(ctx, op.ContainerID)
	if err != nil {
		if ctx.Err() == nil {
			m.applyFailed(op, "生成应用前读取容器详情失败", err, "container", op.ContainerName)
		}
		return
	}
	var config *fpkgen.AppConfig
	var appDir string

	if op.StoredConfig != nil {
		// Generate from stored config
		config, appDir, err = m.generateFromStoredConfig(op.ContainerID, info, op.StoredConfig)
	} else {
		// Generate from container labels
		config, appDir, err = m.generator.GenerateFromContainer(&info)
	}

	if err != nil {
		m.applyFailed(op, "生成 fnOS 应用失败", err, "container", op.ContainerName)
		return
	}
	if op.StoredConfig != nil {
		current := m.isCurrentStoredConfig(op.StoredConfig)
		if op.StoredConfig.Pending {
			current = m.isCurrentPendingConfig(op.StoredConfig)
		}
		if !current {
			slog.Info("面板配置已变更，丢弃按旧配置生成的安装包", "app", config.AppName, "revision", op.StoredConfig.Revision)
			os.RemoveAll(appDir)
			return
		}
	}
	if op.StoredConfig == nil && op.LabelRevision != "" && !m.isCurrentLabelRevision(op.ContainerID, op.LabelRevision) {
		slog.Info("标签配置已变更，丢弃按旧配置生成的安装包", "app", config.AppName, "revision", op.LabelRevision)
		os.RemoveAll(appDir)
		return
	}

	// Check if container was destroyed during generation
	if _, exists := m.containers.Load(op.ContainerID); !exists {
		slog.Info("生成安装包期间容器已被删除，跳过安装", "container", op.ContainerName)
		os.RemoveAll(appDir)
		return
	}

	// Install
	slog.Info("正在安装 fnOS 应用", "app", config.AppName)
	if m.installer != nil {
		if err := m.installer.InstallLocal(appDir, op.Labels); err != nil {
			m.applyFailed(op, "安装 fnOS 应用失败", err, "app", config.AppName)
		} else {
			m.clearAppOwnership(config.AppName, op.ContainerID)
			m.updateContainerState(op.ContainerID, nil, func(state *ContainerState) {
				state.Installed = true
				state.AppName = config.AppName
			})
			m.registry.Register(&app.App{AppName: config.AppName, Status: app.StatusRunning})
			if op.StoredConfig != nil {
				if m.configProvider != nil {
					if err := m.configProvider.MarkApplied(op.StoredConfig.Key, op.StoredConfig.Revision); err != nil {
						slog.Error("标记面板配置为已应用失败", "app", config.AppName, "error", err)
					}
				}
				if err := m.clearLabelRevision(config.AppName); err != nil {
					slog.Error("面板安装后清除标签版本记录失败", "app", config.AppName, "error", err)
				}
			} else if op.LabelRevision != "" {
				if err := m.markLabelRevisionAppliedForContainer(config.AppName, op.LabelRevision, op.ContainerName); err != nil {
					slog.Error("保存已应用的标签版本失败", "app", config.AppName, "error", err)
				}
			}
			slog.Info("fnOS 应用安装成功", "app", config.AppName)
			m.operationSucceeded(startRetryKey(op.ContainerID), "app", config.AppName)
			m.retries.reset(uninstallRetryKey(config.AppName))
		}
	}
	os.RemoveAll(appDir)
}

func (m *Monitor) processDashboardInstall(ctx context.Context, op *AppOperation) {
	if op.StoredConfig != nil && !m.isCurrentPendingConfig(op.StoredConfig) {
		return
	}
	if appName := m.installedAppName(op.ContainerID); appName != "" {
		op.AppName = appName
		m.processDashboardReinstall(ctx, op)
		return
	}
	m.processContainerStart(ctx, op)
}

func (m *Monitor) isCurrentPendingConfig(config *StoredConfig) bool {
	if config == nil || config.Key == "" || m.configProvider == nil {
		return true
	}
	current := m.configProvider.GetByKey(config.Key)
	return current != nil && current.Pending && !current.Deleting && current.Revision == config.Revision
}

func (m *Monitor) isCurrentStoredConfig(config *StoredConfig) bool {
	if config == nil || config.Key == "" || m.configProvider == nil {
		return true
	}
	current := m.configProvider.GetByKey(config.Key)
	if current == nil || current.Deleting {
		return false
	}
	return current.Revision == config.Revision
}

// applyFailed handles a failure to bring up a container's app: it is logged
// with its retry schedule and, for dashboard configs, shown in the panel.
func (m *Monitor) applyFailed(op *AppOperation, msg string, err error, args ...any) {
	m.operationFailed(startRetryKey(op.ContainerID), slog.LevelError, msg, err, args...)
	m.recordDashboardFailure(op.StoredConfig, err)
}

func (m *Monitor) recordDashboardFailure(config *StoredConfig, err error) {
	if config == nil || err == nil || m.configProvider == nil {
		return
	}
	current := m.configProvider.GetByKey(config.Key)
	if current == nil || current.Deleting || current.Revision != config.Revision {
		return
	}
	if markErr := m.configProvider.MarkFailed(config.Key, config.Revision, err.Error()); markErr != nil {
		slog.Error("保存面板操作错误失败", "app", config.AppName, "error", markErr)
	}
}

func (m *Monitor) recordDashboardDeleteFailure(configKey, message string) {
	if configKey == "" || message == "" || m.configProvider == nil {
		return
	}
	current := m.configProvider.GetByKey(configKey)
	if current == nil || !current.Deleting {
		return
	}
	if err := m.configProvider.MarkFailed(configKey, current.Revision, message); err != nil {
		slog.Error("保存面板删除错误失败", "app", current.AppName, "error", err)
	}
}

func (m *Monitor) installedAppName(containerID string) string {
	value, ok := m.containers.Load(containerID)
	if !ok {
		return ""
	}
	state := value.(*ContainerState)
	if !state.Installed {
		return ""
	}
	return state.AppName
}

func (m *Monitor) clearAppOwnership(appName, exceptContainerID string) {
	if appName == "" {
		return
	}
	m.containers.Range(func(key, value any) bool {
		containerID := key.(string)
		if containerID == exceptContainerID {
			return true
		}
		state := value.(*ContainerState)
		if state.AppName == appName {
			m.updateContainerState(containerID, nil, func(current *ContainerState) {
				if current.AppName == appName {
					current.AppName = ""
					current.Installed = false
				}
			})
		}
		return true
	})
}

// generateFromStoredConfig generates an app package from stored config.
func (m *Monitor) generateFromStoredConfig(containerID string, info container.InspectResponse, storedCfg *StoredConfig) (*fpkgen.AppConfig, string, error) {
	config := appConfigFromStored(storedCfg, containerID, strings.TrimPrefix(info.Name, "/"), info.Config.Image)

	// Create temp directory for app package
	appDir, err := os.MkdirTemp(fpkgen.TempDir(), "watchcow-app-*")
	if err != nil {
		return nil, "", fmt.Errorf("failed to create temp dir: %w", err)
	}

	// Generate package files
	if err := m.generator.GenerateFromConfig(config, appDir); err != nil {
		os.RemoveAll(appDir)
		return nil, "", fmt.Errorf("failed to generate package: %w", err)
	}

	return config, appDir, nil
}

func appConfigFromStored(storedCfg *StoredConfig, containerID, containerName, image string) *fpkgen.AppConfig {
	config := &fpkgen.AppConfig{
		AppName:       storedCfg.AppName,
		DisplayName:   storedCfg.DisplayName,
		Description:   storedCfg.Description,
		Version:       storedCfg.Version,
		Maintainer:    storedCfg.Maintainer,
		ContainerID:   containerID,
		ContainerName: containerName,
		Image:         image,
		Icon:          storedCfg.IconBase64, // Base64 data from dashboard upload → Base64IconSource
		Entries:       make([]fpkgen.Entry, 0, len(storedCfg.Entries)),
	}

	// Convert entries (dashboard path: icon comes from config level, not entry level)
	for _, e := range storedCfg.Entries {
		config.Entries = append(config.Entries, appEntryFromStored(e, storedCfg.IconBase64))
	}

	if entry := config.GetDefaultEntry(); entry != nil {
		if entry.Title == "" {
			entry.Title = config.DisplayName
		}
		populateLegacyEntryFields(config)
	}
	return config
}

func appEntryFromStored(entry StoredEntry, defaultIcon string) app.Entry {
	icon := entry.IconBase64
	if icon == "" {
		icon = defaultIcon
	}
	return app.Entry{
		Name:          entry.Name,
		Title:         entry.Title,
		Protocol:      entry.Protocol,
		Port:          entry.Port,
		Path:          entry.Path,
		UIType:        entry.UIType,
		AllUsers:      entry.AllUsers,
		Icon:          icon,
		FileTypes:     append([]string(nil), entry.FileTypes...),
		NoDisplay:     entry.NoDisplay,
		Redirect:      entry.Redirect,
		ForceExternal: entry.ForceExternal,
	}
}

// processStop handles stop operation
func (m *Monitor) processStop(op *AppOperation) {
	v, exists := m.containers.Load(op.ContainerID)
	if !exists {
		slog.Debug("未跟踪该容器，跳过停止处理", "id", op.ContainerID)
		return
	}
	state := v.(*ContainerState)
	if !state.Installed {
		slog.Debug("容器未安装应用，跳过停止", "id", op.ContainerID)
		return
	}
	// The reconciler may queue another stop while one is in flight; once the
	// app is stopped there is nothing left to do.
	if registered := m.registry.Get(state.AppName); registered != nil && registered.Status == app.StatusStopped {
		slog.Debug("应用已停用，跳过停止", "app", state.AppName)
		return
	}
	if m.installer != nil {
		// installer.StopApp logs "正在停止 fnOS 应用" itself.
		if err := m.installer.StopApp(state.AppName); err != nil {
			m.operationFailed(stopRetryKey(op.ContainerID), slog.LevelError, "停止 fnOS 应用失败", err, "app", state.AppName)
			return
		}
		m.registry.UpdateStatus(state.AppName, app.StatusStopped)
		slog.Info("fnOS 应用已停用", "app", state.AppName)
		m.operationSucceeded(stopRetryKey(op.ContainerID), "app", state.AppName)
	}
}

// processDestroy only cleans up the destroyed container. Reconcile other
// containers on the next scan, since a replacement's start may have been missed.
func (m *Monitor) processDestroy(op *AppOperation) {
	m.inventoryScanMu.Lock()
	defer m.inventoryScanMu.Unlock()

	v, exists := m.containers.Load(op.ContainerID)
	if !exists {
		slog.Debug("未跟踪该容器，跳过删除处理", "id", op.ContainerID)
		return
	}
	state := v.(*ContainerState)

	appName := state.AppName
	wasInstalled := state.Installed
	if wasInstalled {
		if err := m.markPendingUninstall(appName); err != nil {
			slog.Error("容器删除后保存待卸载记录失败", "app", appName, "error", err)
		}
	}

	// Remove from tracking
	m.containers.Delete(op.ContainerID)

	// Unregister from app registry
	m.registry.Unregister(appName)
	slog.Debug("已注销应用", "app", appName)

	// Uninstall if was installed
	if wasInstalled {
		if m.installer != nil {
			// installer.Uninstall logs "正在卸载 fnOS 应用" itself.
			if err := m.installer.Uninstall(appName); err != nil {
				// The pending uninstall record makes the periodic check retry.
				m.operationFailed(uninstallRetryKey(appName), slog.LevelError, "容器删除后卸载 fnOS 应用失败", err, "app", appName)
			} else if err := m.clearLabelRevision(appName); err != nil {
				slog.Error("卸载后清除标签版本记录失败", "app", appName, "error", err)
			} else {
				m.operationSucceeded(uninstallRetryKey(appName), "app", appName)
			}
		} else if err := m.clearLabelRevision(appName); err != nil {
			slog.Error("无安装器时清除待卸载记录失败", "app", appName, "error", err)
		}
	}
}

func (m *Monitor) reconcileContainerLifecycle() {
	m.containers.Range(func(key, value any) bool {
		state := value.(*ContainerState)
		switch state.State {
		case "destroyed":
			m.queueReconcileOperation(&AppOperation{Type: "destroy", ContainerID: state.ContainerID})
			return true
		case "exited":
			if state.Installed {
				registered := m.registry.Get(state.AppName)
				if registered == nil || registered.Status != app.StatusStopped {
					m.queueReconcileOperation(&AppOperation{Type: "stop", ContainerID: state.ContainerID})
				}
			}
			return true
		case "running":
		default:
			return true
		}

		if shouldInstall(state.Labels) {
			appName := getAppNameFromLabels(state.Labels, state.ContainerName)
			revision := labelRevisionForState(state)
			registered := m.registry.Get(appName)
			if !state.Installed || state.AppName != appName || !m.isLabelRevisionApplied(appName, revision) || registered == nil || registered.Status != app.StatusRunning {
				storedConfig := m.peekStoredConfigForPorts(state.ContainerID, state.Image, state.Ports, state.LegacyPortOptions)
				previousAppName := ""
				if storedConfig != nil {
					previousAppName = storedConfig.AppName
				}
				m.queueReconcileOperation(&AppOperation{
					Type: "container_start", ContainerID: state.ContainerID, ContainerName: state.ContainerName,
					Labels: maps.Clone(state.Labels), LabelRevision: revision, PreviousAppName: previousAppName,
				})
			}
			return true
		}
		if m.configProvider == nil {
			return true
		}
		config := m.getStoredConfigForPorts(state.ContainerID, state.Image, state.Ports, state.LegacyPortOptions)
		registered := (*app.App)(nil)
		if config != nil {
			registered = m.registry.Get(config.AppName)
		}
		if config != nil && (config.Deleting || config.Pending || !state.Installed || state.AppName != config.AppName || m.appliedLabelAppForContainer(state.ContainerName) != "" || registered == nil || registered.Status != app.StatusRunning) {
			m.queueStoredConfigOperation(state.ContainerID, state.ContainerName, state.Labels, config, true)
		}
		return true
	})
}

func (m *Monitor) labelAppHasMultipleOwners(containerID, appName string) bool {
	if appName == "" {
		return false
	}
	owners := 0
	m.containers.Range(func(key, value any) bool {
		state := value.(*ContainerState)
		if state.State != "running" || !shouldInstall(state.Labels) || getAppNameFromLabels(state.Labels, state.ContainerName) != appName {
			return true
		}
		owners++
		return owners < 2
	})
	return owners > 1
}

func (m *Monitor) currentDesiredApps() (map[string]bool, map[string]string) {
	apps := make(map[string]bool)
	byContainer := make(map[string]string)
	m.containers.Range(func(_, value any) bool {
		state := value.(*ContainerState)
		if state.State == "destroyed" {
			return true
		}
		appName := ""
		if shouldInstall(state.Labels) {
			appName = getAppNameFromLabels(state.Labels, state.ContainerName)
		} else if m.configProvider != nil {
			config := m.peekStoredConfigForPorts(state.ContainerID, state.Image, state.Ports, state.LegacyPortOptions)
			if config == nil && state.State != "running" {
				// Even ambiguous ownership is grounds to defer automatic deletion.
				candidates := m.configProvider.GetCompatibleCandidates(state.Image, state.Ports, state.LegacyPortOptions)
				if state.PortsIncomplete {
					candidates = m.configProvider.GetAllConfigs()
				}
				for _, candidate := range candidates {
					if IsUnnamedConfigForImage(candidate.Key, state.Image) && candidate.Config != nil && !candidate.Config.Deleting {
						apps[candidate.Config.AppName] = true
					}
				}
			}
			if config != nil && !config.Deleting {
				appName = config.AppName
			}
		}
		if appName != "" {
			apps[appName] = true
			byContainer[strings.TrimPrefix(state.ContainerName, "/")] = appName
		}
		return true
	})
	return apps, byContainer
}

func (m *Monitor) reconcileRemovalIntents() {
	// Absence is meaningful only after Docker has returned a complete list.
	// A transient daemon/socket failure must never be interpreted as removing
	// every managed container.
	if !m.inventoryReady.Load() {
		return
	}
	queued := make(map[string]bool)
	if m.configProvider != nil {
		for _, match := range m.configProvider.GetDeletingConfigs() {
			if match.Config == nil || match.Config.AppName == "" || queued[match.Config.AppName] {
				continue
			}
			queued[match.Config.AppName] = true
			m.queueReconcileOperation(&AppOperation{
				Type: "dashboard_uninstall", AppName: match.Config.AppName, ConfigKey: match.Key,
			})
		}
	}

	desiredApps, desiredByContainer := m.currentDesiredApps()
	if m.configProvider != nil {
		for _, match := range m.configProvider.GetAllConfigs() {
			config := match.Config
			if config == nil || config.Deleting || config.AppName == "" || desiredApps[config.AppName] {
				continue
			}
			if !m.isPendingUninstall(config.AppName) && !m.cachedIsAppInstalled(config.AppName) {
				continue
			}
			if err := m.markPendingUninstall(config.AppName); err != nil {
				slog.Error("保存孤立面板应用的清理记录失败", "app", config.AppName, "error", err)
			}
		}
	}
	for containerName, appName := range m.labelOwnerSnapshot() {
		if desiredByContainer[containerName] == appName {
			continue
		}
		if err := m.markPendingUninstall(appName); err != nil {
			slog.Error("保存孤立标签应用的清理记录失败", "app", appName, "error", err)
		}
	}
	for _, appName := range m.pendingUninstallApps() {
		if desiredApps[appName] || queued[appName] {
			continue
		}
		queued[appName] = true
		m.queueReconcileOperation(&AppOperation{Type: "orphan_uninstall", AppName: appName})
	}
}

func (m *Monitor) runReconciler(ctx context.Context) {
	// Keep startup and recovery on the same schedule, independently of
	// whether the event stream has connected or has missed any events.
	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()
	m.scanContainers(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.scanContainers(ctx)
		}
	}
}

// queueStoredConfigOperation applies a dashboard config. periodic is true for
// the periodic check, which honours the retry backoff and stays quiet about
// configs waiting for the user.
func (m *Monitor) queueStoredConfigOperation(containerID, containerName string, labels map[string]string, config *StoredConfig, periodic bool) {
	if config == nil {
		return
	}
	if config.LastError != "" && !config.Pending && !config.Deleting {
		if !periodic {
			slog.Info("配置被阻塞，等待在配置面板中处理", "app", config.AppName, "error", config.LastError)
		}
		return
	}
	op := &AppOperation{
		Type:            "container_start",
		ContainerID:     containerID,
		ContainerName:   containerName,
		Labels:          maps.Clone(labels),
		StoredConfig:    config,
		PreviousAppName: m.appliedLabelAppForContainer(containerName),
	}
	if config.Deleting {
		op.Type = "dashboard_uninstall"
		op.AppName = config.AppName
		op.ConfigKey = config.Key
	}
	if periodic && !m.retries.ready(operationRetryKey(op), time.Now()) {
		return
	}
	if m.queueOperation(op) {
		return
	}
	if config.Deleting && m.configProvider != nil {
		m.recordDashboardDeleteFailure(config.Key, "操作队列已满，请重试")
		return
	}
	m.recordDashboardFailure(config, fmt.Errorf("操作队列已满，请重试"))
}

// queueOperation sends an operation to the worker (fire and forget, no wait).
// It returns false when the bounded queue cannot accept the operation.
func (m *Monitor) queueOperation(op *AppOperation) bool {
	// Mark the work queued before sending: the worker may finish it before
	// this function would get to run again.
	key := operationRetryKey(op)
	m.retries.begin(key)
	select {
	case m.opQueue <- op:
		return true
	default:
		m.retries.end(key)
		slog.Warn("操作队列已满，丢弃该操作", "type", op.Type, "app", op.AppName)
		return false
	}
}

// Start starts monitoring Docker containers
func (m *Monitor) Start(ctx context.Context) {
	slog.Info("正在启动 Docker 监控...")

	// Stop must cancel in-flight Docker requests as well as idle workers.
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		select {
		case <-ctx.Done():
		case <-m.stopCh:
		}
	}()

	// Start operation worker for serializing all state changes
	go m.runOperationWorker(ctx)

	go m.listenToDockerEvents(ctx)
	go m.runReconciler(ctx)
}

func (m *Monitor) listenToDockerEvents(ctx context.Context) {
	for {
		err := m.consumeDockerEvents(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		slog.Warn("Docker 事件订阅中断，将重新连接", "error", err, "retry_in", formatRetryDelay(eventReconnectDelay))
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-time.After(eventReconnectDelay):
		}
	}
}

func (m *Monitor) consumeDockerEvents(ctx context.Context) error {
	if err := m.negotiateDockerAPI(ctx); err != nil {
		return err
	}

	// Subscribe to every container event so the run log shows the full
	// lifecycle; only start/stop/die/destroy drive app operations.
	eventFilters := make(client.Filters).
		Add("type", string(events.ContainerEventType))

	// Events waits for response headers before returning.
	// Cancel a stalled connection attempt, but keep a quiet, open stream alive.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := time.AfterFunc(dockerConnectTimeout, cancel)
	eventStream := m.cli.Events(streamCtx, client.EventsListOptions{
		Filters: eventFilters,
	})
	if !timer.Stop() {
		return fmt.Errorf("建立 Docker 事件订阅超时（%s）: %w", dockerConnectTimeout, context.DeadlineExceeded)
	}
	// A scan already in progress may predate events missed during the gap.
	// Wait for a scan started under this subscription before inferring owners.
	m.eventSubscription.Add(1)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.stopCh:
			return nil
		case err, ok := <-eventStream.Err:
			if !ok || err == nil {
				return errors.New("Docker 事件错误通道已关闭")
			}
			return err
		case event, ok := <-eventStream.Messages:
			if !ok {
				return errors.New("Docker 事件通道已关闭")
			}
			m.eventLogger.log(event)
			// Only lifecycle events drive app operations. Skipping the rest
			// (notably exec_* from every health check) keeps them from
			// waiting on inventoryScanMu during a container scan.
			if drivesAppLifecycle(event.Action) {
				m.handleDockerEvent(ctx, event)
			}
		}
	}
}

// handleDockerEvent processes a Docker event
func (m *Monitor) handleDockerEvent(ctx context.Context, event events.Message) {
	m.inventoryScanMu.Lock()
	defer m.inventoryScanMu.Unlock()

	containerName := event.Actor.Attributes["name"]
	containerID := event.Actor.ID
	if len(containerID) > 12 {
		containerID = containerID[:12]
	}

	switch event.Action {
	case "start":
		slog.Debug("容器已启动", "container", containerName, "id", containerID)
		// Starting the container over is a fresh attempt.
		m.retries.reset(startRetryKey(containerID), stopRetryKey(containerID))

		// Inspect container to get full info
		info, err := m.inspectContainer(ctx, containerID)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("读取启动容器详情失败，将在下次扫描时重新检查", "container", containerName, "id", containerID, "error", err)
			}
			return
		}

		identityPorts, webPorts := extractPortMappings(info.NetworkSettings.Ports)
		legacyPortOptions := legacyPortOptions(info.NetworkSettings.Ports)
		networkMode := normalizeNetworkMode(string(info.HostConfig.NetworkMode))

		// Publish a complete runtime snapshot while preserving install ownership.
		m.updateContainerState(containerID, func() *ContainerState {
			return &ContainerState{
				ContainerID:   containerID,
				ContainerName: containerName,
			}
		}, func(state *ContainerState) {
			state.ContainerName = containerName
			state.Image = info.Config.Image
			state.State = "running"
			state.Ports = maps.Clone(identityPorts)
			state.WebPorts = maps.Clone(webPorts)
			state.LegacyPortOptions = cloneStringSliceMap(legacyPortOptions)
			state.Labels = maps.Clone(info.Config.Labels)
			state.NetworkMode = networkMode
			state.PortsIncomplete = false
		})

		// Check if should install: either has label config or has stored config
		hasLabelConfig := shouldInstall(info.Config.Labels)
		if hasLabelConfig && m.scannedSubscription != m.eventSubscription.Load() {
			slog.Debug("等待全量扫描确认标签应用归属", "container", containerName)
			return
		}
		storedConfig := m.lookupStoredConfigForPorts(containerID, info.Config.Image, identityPorts, legacyPortOptions, lookupStartEvent)

		if hasLabelConfig {
			previousAppName := ""
			if storedConfig != nil {
				previousAppName = storedConfig.AppName
			}
			m.queueOperation(&AppOperation{
				Type:            "container_start",
				ContainerID:     containerID,
				ContainerName:   containerName,
				Labels:          info.Config.Labels,
				LabelRevision:   labelConfigRevision(containerName, info.Config.Image, networkMode, webPorts, info.Config.Labels),
				PreviousAppName: previousAppName,
			})
		} else if storedConfig != nil {
			m.queueStoredConfigOperation(containerID, containerName, info.Config.Labels, storedConfig, false)
		}

	case "stop", "die":
		slog.Debug("容器已停止", "container", containerName, "id", containerID)

		// Update state
		m.updateContainerState(containerID, nil, func(state *ContainerState) {
			state.State = "exited"
		})

		// docker stop emits both die and stop for one exit. die is sent for
		// every exit (crashes included), so only it queues the app stop.
		if event.Action == "die" {
			m.queueOperation(&AppOperation{
				Type:        "stop",
				ContainerID: containerID,
			})
		}

	case "destroy":
		slog.Debug("容器已删除", "container", containerName, "id", containerID)
		m.updateContainerState(containerID, nil, func(state *ContainerState) {
			state.State = "destroyed"
		})

		// Queue destroy operation (processDestroy will handle cleanup and uninstall)
		m.queueOperation(&AppOperation{
			Type:        "destroy",
			ContainerID: containerID,
		})
	}
}

func extractPortMappings(portMap network.PortMap) (map[string]string, map[string]string) {
	identityPorts := make(map[string]string)
	webPorts := make(map[string]string)
	ports := sortedPublishedPorts(portMap)
	for _, port := range ports {
		hostPort := preferredHostPort(portMap[port])
		if hostPort == "" {
			continue
		}
		identityPorts[port.Port()+"/"+string(port.Proto())] = hostPort
		if port.Proto() == "tcp" {
			webPorts[port.Port()] = hostPort
		}
	}
	return identityPorts, webPorts
}

func sortedPublishedPorts(portMap network.PortMap) []network.Port {
	ports := make([]network.Port, 0, len(portMap))
	for port := range portMap {
		ports = append(ports, port)
	}
	sort.Slice(ports, func(i, j int) bool {
		if ports[i].Num() != ports[j].Num() {
			return ports[i].Num() < ports[j].Num()
		}
		if ports[i].Proto() == "tcp" && ports[j].Proto() != "tcp" {
			return true
		}
		if ports[j].Proto() == "tcp" && ports[i].Proto() != "tcp" {
			return false
		}
		return ports[i].Proto() < ports[j].Proto()
	})
	return ports
}

func preferredHostPort(bindings []network.PortBinding) string {
	candidates := sortedPortBindings(bindings)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0].HostPort
}

func sortedPortBindings(bindings []network.PortBinding) []network.PortBinding {
	candidates := make([]network.PortBinding, 0, len(bindings))
	for _, binding := range bindings {
		if binding.HostPort != "" {
			candidates = append(candidates, binding)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].HostPort != candidates[j].HostPort {
			return lessPort(candidates[i].HostPort, candidates[j].HostPort)
		}
		return candidates[i].HostIP.Compare(candidates[j].HostIP) < 0
	})
	return candidates
}

func legacyPortOptions(portMap network.PortMap) map[string][]string {
	sets := make(map[string]map[string]bool)
	for _, port := range sortedPublishedPorts(portMap) {
		for _, binding := range sortedPortBindings(portMap[port]) {
			containerPort := port.Port()
			if sets[containerPort] == nil {
				sets[containerPort] = make(map[string]bool)
			}
			sets[containerPort][binding.HostPort] = true
		}
	}
	return sortedPortOptions(sets)
}

func sortedPortOptions(sets map[string]map[string]bool) map[string][]string {
	options := make(map[string][]string, len(sets))
	for containerPort, values := range sets {
		for hostPort := range values {
			options[containerPort] = append(options[containerPort], hostPort)
		}
		sort.Slice(options[containerPort], func(i, j int) bool {
			return lessPort(options[containerPort][i], options[containerPort][j])
		})
	}
	return options
}

func extractPorts(portMap network.PortMap) map[string]string {
	_, webPorts := extractPortMappings(portMap)
	return webPorts
}

func extractSummaryPortMappings(ports []container.PortSummary) (map[string]string, map[string]string) {
	return extractPortMappings(summaryPortMap(ports))
}

func summaryPortMap(ports []container.PortSummary) network.PortMap {
	portMap := make(network.PortMap)
	for _, published := range ports {
		if published.PublicPort == 0 {
			continue
		}
		protocol := published.Type
		if protocol == "" {
			protocol = "tcp"
		}
		port, ok := network.PortFrom(published.PrivatePort, network.IPProtocol(protocol))
		if !ok {
			continue
		}
		portMap[port] = append(portMap[port], network.PortBinding{
			HostIP:   published.IP,
			HostPort: fmt.Sprintf("%d", published.PublicPort),
		})
	}
	return portMap
}

// getAppNameFromLabels extracts appName from labels
func getAppNameFromLabels(labels map[string]string, containerName string) string {
	appName := labels["watchcow.appname"]
	if appName == "" {
		appName = app.DefaultAppName(containerName)
	}
	return appName
}

// shouldInstall checks if a container should be installed as fnOS app
func shouldInstall(labels map[string]string) bool {
	// Check watchcow.enable label
	if labels["watchcow.enable"] != "true" {
		return false
	}

	// Check watchcow.install label (default to "fnos" if enable is true)
	installMode := labels["watchcow.install"]
	return installMode == "fnos" || installMode == "true" || installMode == ""
}

// scanContainers refreshes the inventory even when Docker delivers no events.
// Reconcile only after every row is visible, so ownership and legacy config
// lookup see the whole snapshot.
func (m *Monitor) scanContainers(ctx context.Context) {
	m.inventoryScanMu.Lock()
	defer m.inventoryScanMu.Unlock()

	subscription := m.eventSubscription.Load()
	started := time.Now()
	containers, err := m.listContainerStates(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		// Suspend removal inference. An unrelated failed inspect does not
		// invalidate the initial scan of a still-connected event stream.
		m.inventoryReady.Store(false)
		m.confirmRemovalsAfter = time.Time{}
		slog.Error("扫描 Docker 容器失败，将在下次扫描时重试", "duration", time.Since(started), "error", err)
		return
	}
	// A starting daemon can return an empty or partial list while restoring
	// containers. Discover apps immediately, but give Docker time before
	// inferring removals at startup, after a failure, or on a new empty list.
	// Readiness stays set across routine scans so queued cleanup is not
	// dropped merely because the next scan is in progress.
	empty := len(containers) == 0
	if m.confirmRemovalsAfter.IsZero() || (empty && !m.lastListEmpty) {
		m.inventoryReady.Store(false)
		m.confirmRemovalsAfter = time.Now().Add(time.Minute)
		slog.Info("正在重新确认 Docker 容器列表，暂缓清理缺失的应用", "count", len(containers))
	}
	m.lastListEmpty = empty

	seenIDs := make(map[string]bool, len(containers))
	for _, state := range containers {
		seenIDs[state.ContainerID] = true
		if value, ok := m.containers.Load(state.ContainerID); ok && value.(*ContainerState).State == "destroyed" {
			continue
		}
		m.updateContainerState(state.ContainerID, func() *ContainerState {
			return &ContainerState{ContainerID: state.ContainerID, ContainerName: state.ContainerName}
		}, func(current *ContainerState) {
			current.ContainerName = state.ContainerName
			current.Image = state.Image
			current.State = state.State
			current.Ports = maps.Clone(state.Ports)
			current.WebPorts = maps.Clone(state.WebPorts)
			current.LegacyPortOptions = cloneStringSliceMap(state.LegacyPortOptions)
			current.PortsIncomplete = state.PortsIncomplete
			current.Labels = maps.Clone(state.Labels)
			current.NetworkMode = state.NetworkMode
		})
	}
	if !time.Now().Before(m.confirmRemovalsAfter) {
		m.containers.Range(func(key, _ any) bool {
			containerID := key.(string)
			if !seenIDs[containerID] {
				m.updateContainerState(containerID, nil, func(state *ContainerState) {
					state.State = "destroyed"
				})
			}
			return true
		})
		m.inventoryReady.Store(true)
	}
	m.scannedSubscription = subscription
	m.pruneRetries()
	m.reconcileContainerLifecycle()
	m.reconcileRemovalIntents()
}

// listContainerStates reads one Docker snapshot. List rows are completed from
// inspect data where they are known to be lossy:
//   - a stopped container's row omits even its fixed published ports;
//   - a row reports an image whose tag has since moved as its sha256 ID,
//     while events and generated packages use the configured Config.Image.
//
// Both facts are fixed when the container is created, so they are cached per
// container and each snapshot normally costs a single ContainerList call.
func (m *Monitor) listContainerStates(ctx context.Context) ([]*ContainerState, error) {
	// Bound the entire snapshot, including any supplementary inspects.
	ctx, cancel := context.WithTimeout(ctx, reconcileInterval)
	defer cancel()
	if err := m.negotiateDockerAPI(ctx); err != nil {
		return nil, err
	}
	list, err := m.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(list.Items))
	states := make([]*ContainerState, 0, len(list.Items))
	for _, row := range list.Items {
		present[row.ID] = true
		state := containerStateFromSummary(row)
		needBindings := state.State != "running" && len(state.Ports) == 0
		if needBindings || strings.HasPrefix(state.Image, "sha256:") {
			details, err := m.containerDetails(ctx, row.ID, state.State, needBindings)
			if cerrdefs.IsNotFound(err) {
				// Removed between list and inspect. Treat it like any container
				// absent from the list; its destroy event is handled separately.
				continue
			}
			if err != nil {
				// Without the real image or bindings, ownership of unnamed
				// configs cannot be decided safely, so fail the whole snapshot.
				return nil, fmt.Errorf("读取容器 %s 的配置失败: %w", state.ContainerName, err)
			}
			if details.image != "" {
				state.Image = details.image
			}
			if needBindings {
				state.PortsIncomplete = details.incomplete
				state.Ports, state.WebPorts = extractPortMappings(details.bindings)
				state.LegacyPortOptions = legacyPortOptions(details.bindings)
			}
		}
		states = append(states, state)
	}
	m.pruneContainerDetails(present)
	return states, nil
}

// containerDetails holds inspect data that does not change while a container
// stays in the same list state.
type containerDetails struct {
	image string // Config.Image, fixed at creation

	// Bindings are cached only when they came solely from the creation-time
	// HostConfig; a live assignment can change on the next start.
	hasBindings   bool
	bindingsState string
	bindings      network.PortMap // usable fixed host bindings
	incomplete    bool            // some binding was dynamic and is unknown now
}

func (m *Monitor) containerDetails(ctx context.Context, id, listState string, needBindings bool) (containerDetails, error) {
	m.detailsMu.Lock()
	cached, ok := m.details[id]
	m.detailsMu.Unlock()
	if ok && (!needBindings || (cached.hasBindings && cached.bindingsState == listState)) {
		return cached, nil
	}

	info, err := m.inspectContainer(ctx, id)
	if err != nil {
		return containerDetails{}, err
	}
	details, live, err := detailsFromInspect(info)
	if err != nil {
		return containerDetails{}, err
	}
	details.bindingsState = listState
	result := details
	if live {
		details.hasBindings, details.bindings, details.incomplete = false, nil, false
	}

	m.detailsMu.Lock()
	if m.details == nil {
		m.details = make(map[string]containerDetails)
	}
	m.details[id] = details
	m.detailsMu.Unlock()
	return result, nil
}

// pruneContainerDetails drops cached details for containers no longer listed.
func (m *Monitor) pruneContainerDetails(present map[string]bool) {
	m.detailsMu.Lock()
	defer m.detailsMu.Unlock()
	for id := range m.details {
		if !present[id] {
			delete(m.details, id)
		}
	}
}

// detailsFromInspect reports whether the bindings used a live assignment.
func detailsFromInspect(info container.InspectResponse) (containerDetails, bool, error) {
	var details containerDetails
	if info.HostConfig == nil {
		return details, false, errors.New("缺少 HostConfig")
	}
	if info.Config != nil {
		details.image = info.Config.Image
	}
	// Prefer a still-live assignment, otherwise use the configured fixed
	// binding. A range or an empty HostPort cannot identify the former port.
	bindings := make(network.PortMap)
	for port, options := range info.HostConfig.PortBindings {
		bindings[port] = options
	}
	live := false
	if info.NetworkSettings != nil {
		for port, assigned := range info.NetworkSettings.Ports {
			if len(assigned) > 0 {
				bindings[port] = assigned
				live = true
			}
		}
	}
	fixed := make(network.PortMap)
	for port, options := range bindings {
		for _, binding := range options {
			number, err := strconv.ParseUint(binding.HostPort, 10, 16)
			if err != nil || number == 0 {
				details.incomplete = true
				continue
			}
			fixed[port] = append(fixed[port], binding)
		}
	}
	if info.HostConfig.PublishAllPorts && info.Config != nil {
		for port := range info.Config.ExposedPorts {
			if len(fixed[port]) == 0 {
				details.incomplete = true
			}
		}
	}
	details.hasBindings = true
	details.bindings = fixed
	return details, live, nil
}

// Unnamed keys identify containers solely by image and published ports.
// If Docker has released a dynamic port, ownership needs a running snapshot.
func IsUnnamedConfigForImage(key, image string) bool {
	keyImage, suffix, ok := strings.Cut(key, "|")
	return ok && keyImage == image && !strings.HasPrefix(suffix, "@")
}

func containerStateFromSummary(ctr container.Summary) *ContainerState {
	containerID := ctr.ID
	if len(containerID) > 12 {
		containerID = containerID[:12]
	}
	containerName := ""
	if len(ctr.Names) > 0 {
		containerName = strings.TrimPrefix(ctr.Names[0], "/")
	}
	summaryPorts := summaryPortMap(ctr.Ports)
	identityPorts, webPorts := extractPortMappings(summaryPorts)
	return &ContainerState{
		ContainerID:       containerID,
		ContainerName:     containerName,
		Image:             ctr.Image,
		State:             string(ctr.State),
		Ports:             identityPorts,
		WebPorts:          webPorts,
		LegacyPortOptions: legacyPortOptions(summaryPorts),
		Labels:            maps.Clone(ctr.Labels),
		NetworkMode:       normalizeNetworkMode(ctr.HostConfig.NetworkMode),
	}
}

func normalizeNetworkMode(mode string) string {
	if mode == "default" {
		return "bridge"
	}
	return mode
}

// Stop stops the monitor
func (m *Monitor) Stop() {
	m.stopOnce.Do(func() {
		close(m.stopCh)

		if m.cli != nil {
			if err := m.cli.Close(); err != nil {
				slog.Warn("关闭 Docker 客户端出错", "error", err)
			}
		}
	})
}

func populateLegacyEntryFields(appInstance *app.App) {
	entry := appInstance.GetDefaultEntry()
	if entry == nil {
		return
	}
	appInstance.Protocol = entry.Protocol
	appInstance.Port = entry.Port
	appInstance.Path = entry.Path
	appInstance.UIType = entry.UIType
	appInstance.AllUsers = entry.AllUsers
}

func labelOrDefault(labels map[string]string, key, fallback string) string {
	if value := labels[key]; value != "" {
		return value
	}
	return fallback
}

func firstHostPort(ports map[string]string) string {
	containerPorts := make([]string, 0, len(ports))
	for containerPort := range ports {
		containerPorts = append(containerPorts, containerPort)
	}
	sort.Slice(containerPorts, func(i, j int) bool {
		return lessPort(containerPorts[i], containerPorts[j])
	})
	if len(containerPorts) == 0 {
		return ""
	}
	return ports[containerPorts[0]]
}

func lessPort(a, b string) bool {
	aPort, aErr := strconv.Atoi(a)
	bPort, bErr := strconv.Atoi(b)
	if aErr == nil && bErr == nil && aPort != bPort {
		return aPort < bPort
	}
	return a < b
}

func webPortsForState(state *ContainerState) map[string]string {
	if state.WebPorts != nil {
		return state.WebPorts
	}
	return state.Ports
}

// EntriesFromLabels resolves entry defaults exactly as for an installed package.
func EntriesFromLabels(containerName, image string, labels, ports map[string]string) []app.Entry {
	displayName := labelOrDefault(labels, "watchcow.display_name", fpkgen.PrettifyName(containerName))
	icon := labelOrDefault(labels, "watchcow.icon", fpkgen.DefaultIconForImage(image))
	port := labelOrDefault(labels, "watchcow.service_port", firstHostPort(ports))
	return fpkgen.ParseEntries(labels, displayName, icon, port)
}

// ContainerInfo represents container information for the dashboard.
type ContainerInfo struct {
	ID                string
	Name              string
	Image             string
	State             string
	Ports             map[string]string   // TCP containerPort -> hostPort
	IdentityPorts     map[string]string   // Protocol-qualified published ports used for new storage keys
	PortsIncomplete   bool                // A stopped container had dynamically assigned host ports.
	LegacyPortOptions map[string][]string // All host bindings accepted when matching old protocol-less keys
	Labels            map[string]string
	NetworkMode       string
}

// ListAllContainers reads a live snapshot for the dashboard and redirects.
func (m *Monitor) ListAllContainers(ctx context.Context) ([]ContainerInfo, error) {
	states, err := m.readLiveSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]ContainerInfo, 0, len(states))
	for _, state := range states {
		result = append(result, ContainerInfo{
			ID: state.ContainerID, Name: state.ContainerName, Image: state.Image, State: state.State,
			Ports: state.WebPorts, IdentityPorts: state.Ports, PortsIncomplete: state.PortsIncomplete, LegacyPortOptions: state.LegacyPortOptions,
			Labels: state.Labels, NetworkMode: state.NetworkMode,
		})
	}
	return result, nil
}

// LabelAppName returns the package claimed by the container's current labels.
func LabelAppName(labels map[string]string, containerName string) string {
	if !shouldInstall(labels) {
		return ""
	}
	return getAppNameFromLabels(labels, containerName)
}

// TriggerUninstall queues an app uninstall operation (called from dashboard when config is deleted).
func (m *Monitor) TriggerUninstall(containerID, appName, configKey string) {
	if appName == "" {
		return
	}

	slog.Info("正在从面板提交应用卸载", "app", appName)
	m.retries.reset(uninstallRetryKey(appName))

	if !m.queueOperation(&AppOperation{
		Type:        "dashboard_uninstall",
		ContainerID: containerID,
		AppName:     appName,
		ConfigKey:   configKey,
	}) && m.configProvider != nil {
		m.recordDashboardDeleteFailure(configKey, "操作队列已满，请重试")
	}
}

// processDashboardUninstall handles uninstall triggered from dashboard.
func (m *Monitor) processDashboardUninstall(op *AppOperation) {
	appName := op.AppName
	if appName == "" {
		return
	}
	if m.labelSourceOwnsApp(appName) {
		m.operationFailed(uninstallRetryKey(appName), slog.LevelWarn, "应用由标签配置接管，跳过面板卸载", nil, "app", appName)
		m.recordDashboardDeleteFailure(op.ConfigKey, "应用当前由 labels 配置接管，无法从 Dashboard 卸载")
		return
	}
	if m.appHasActiveDesiredOwner(appName) {
		m.operationFailed(uninstallRetryKey(appName), slog.LevelWarn, "应用仍被另一个活动配置使用，跳过面板卸载", nil, "app", appName)
		m.recordDashboardDeleteFailure(op.ConfigKey, "应用仍由另一个活动配置使用，无法卸载")
		return
	}
	if op.ConfigKey != "" && m.configProvider != nil {
		current := m.configProvider.GetByKey(op.ConfigKey)
		if current == nil || !current.Deleting {
			slog.Info("删除意图已变更，跳过过期的面板卸载", "app", appName, "key", op.ConfigKey)
			return
		}
	}

	slog.Info("正在处理面板卸载", "app", appName)
	if err := m.markPendingUninstall(appName); err != nil {
		slog.Error("保存面板待卸载记录失败", "app", appName, "error", err)
	}

	// Uninstall from fnOS
	if m.installer != nil && m.installer.IsAppInstalled(appName) {
		if err := m.installer.Uninstall(appName); err != nil {
			m.operationFailed(uninstallRetryKey(appName), slog.LevelError, "配置面板卸载失败", err, "app", appName)
			m.recordFailedUninstallStatus(appName, err)
			m.recordDashboardDeleteFailure(op.ConfigKey, err.Error())
			return
		}
	}

	// Unregister only after the system package is actually gone.
	m.registry.Unregister(appName)
	if err := m.clearLabelRevision(appName); err != nil {
		slog.Error("面板卸载后清除标签版本记录失败", "app", appName, "error", err)
	}

	// Clear installed state for any container with this app name
	m.containers.Range(func(key, value any) bool {
		state := value.(*ContainerState)
		if state.AppName == appName {
			m.updateContainerState(key.(string), nil, func(current *ContainerState) {
				if current.AppName == appName {
					current.AppName = ""
					current.Installed = false
				}
			})
		}
		return true
	})
	if m.configProvider != nil && op.ConfigKey != "" {
		if err := m.configProvider.CompleteDelete(appName); err != nil {
			m.operationFailed(uninstallRetryKey(appName), slog.LevelError, "完成面板配置删除失败", err, "app", appName)
			return
		}
	}

	slog.Info("配置面板卸载已完成", "app", appName)
	m.operationSucceeded(uninstallRetryKey(appName), "app", appName)
}

func (m *Monitor) processOrphanUninstall(op *AppOperation) {
	appName := op.AppName
	if !m.inventoryReady.Load() || appName == "" || !m.isPendingUninstall(appName) || m.appHasActiveDesiredOwner(appName) {
		return
	}
	if m.installer != nil && m.installer.IsAppInstalled(appName) {
		if err := m.installer.Uninstall(appName); err != nil {
			m.operationFailed(uninstallRetryKey(appName), slog.LevelError, "卸载孤立 fnOS 应用失败", err, "app", appName)
			m.recordFailedUninstallStatus(appName, err)
			return
		}
	}
	m.registry.Unregister(appName)
	m.clearAppOwnership(appName, "")
	if err := m.clearLabelRevision(appName); err != nil {
		m.operationFailed(uninstallRetryKey(appName), slog.LevelError, "完成孤立应用清理失败", err, "app", appName)
		return
	}
	m.operationSucceeded(uninstallRetryKey(appName), "app", appName)
}

func (m *Monitor) appHasActiveDesiredOwner(appName string) bool {
	if appName == "" {
		return false
	}
	desired, _ := m.currentDesiredApps()
	return desired[appName]
}

func (m *Monitor) labelSourceOwnsApp(appName string) bool {
	owned := false
	m.containers.Range(func(_, value any) bool {
		state := value.(*ContainerState)
		if shouldInstall(state.Labels) && getAppNameFromLabels(state.Labels, state.ContainerName) == appName {
			owned = true
			return false
		}
		return true
	})
	return owned
}

// processDashboardReinstall handles config update: uninstall old app, then install with new config.
func (m *Monitor) processDashboardReinstall(ctx context.Context, op *AppOperation) {
	if op.StoredConfig != nil {
		if op.ForceReconcile {
			if !m.isCurrentStoredConfig(op.StoredConfig) {
				return
			}
		} else if !m.isCurrentPendingConfig(op.StoredConfig) {
			return
		}
	}
	if op.StoredConfig == nil && op.LabelRevision != "" && !m.isCurrentLabelRevision(op.ContainerID, op.LabelRevision) {
		return
	}
	oldAppName := m.installedAppName(op.ContainerID)
	desiredAppName := op.AppName
	if op.StoredConfig != nil {
		desiredAppName = op.StoredConfig.AppName
	} else {
		desiredAppName = getAppNameFromLabels(op.Labels, op.ContainerName)
	}
	if op.PreviousAppName != "" && m.installer != nil && m.installer.IsAppInstalled(op.PreviousAppName) {
		oldAppName = op.PreviousAppName
	}
	if oldAppName == "" && m.installer != nil && desiredAppName != "" && m.installer.IsAppInstalled(desiredAppName) {
		oldAppName = desiredAppName
	}
	if oldAppName == "" {
		m.processContainerStartWithMode(ctx, op, true)
		return
	}

	// Step 1: Uninstall the old app
	slog.Info("正在卸载旧应用以便重新安装", "app", oldAppName)
	if oldAppName != "" && m.installer != nil {
		if err := m.installer.Uninstall(oldAppName); err != nil {
			m.recordFailedUninstallStatus(oldAppName, err)
			m.applyFailed(op, "卸载失败，无法重新安装", err, "app", oldAppName)
			return
		}
	}
	m.registry.Unregister(oldAppName)
	if err := m.clearLabelRevision(oldAppName); err != nil {
		slog.Error("卸载后清除标签版本记录失败", "app", oldAppName, "error", err)
	}

	// The package has a single system identity. Clear every previous owner so a
	// later destroy event cannot uninstall the package after it is reinstalled.
	m.clearAppOwnership(oldAppName, "")
	if op.StoredConfig != nil {
		current := m.isCurrentPendingConfig(op.StoredConfig)
		if op.ForceReconcile {
			current = m.isCurrentStoredConfig(op.StoredConfig)
		}
		if !current {
			slog.Info("卸载后跳过过期的面板配置", "app", op.StoredConfig.AppName, "revision", op.StoredConfig.Revision)
			return
		}
	}
	if op.StoredConfig == nil && op.LabelRevision != "" && !m.isCurrentLabelRevision(op.ContainerID, op.LabelRevision) {
		slog.Info("卸载后跳过过期的标签配置", "app", desiredAppName, "revision", op.LabelRevision)
		return
	}
	if oldAppName != desiredAppName && desiredAppName != "" && m.installer != nil && m.installer.IsAppInstalled(desiredAppName) {
		slog.Info("同步前先移除过期的应用包", "app", desiredAppName)
		if err := m.installer.Uninstall(desiredAppName); err != nil {
			m.recordFailedUninstallStatus(desiredAppName, err)
			m.applyFailed(op, "过期应用包卸载失败，无法完成同步", err, "app", desiredAppName)
			return
		}
		m.registry.Unregister(desiredAppName)
		if err := m.clearLabelRevision(desiredAppName); err != nil {
			slog.Error("清除过期的标签版本记录失败", "app", desiredAppName, "error", err)
		}
		m.clearAppOwnership(desiredAppName, "")
	}

	// Step 2: Always regenerate and install the new config. The ordinary
	// container-start path intentionally reuses an existing installed app.
	slog.Info("正在按新配置安装应用", "container", op.ContainerName)
	m.processContainerStartWithMode(ctx, op, true)
}

func (m *Monitor) recordFailedUninstallStatus(appName string, err error) {
	var restoreErr *fpkgen.RestoreStoppedAppError
	if errors.As(err, &restoreErr) {
		m.registry.UpdateStatus(appName, app.StatusStopped)
	}
}
