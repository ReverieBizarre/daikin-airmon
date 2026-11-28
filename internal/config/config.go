package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// Thresholds defines alert/exceedance limits for each air quality metric.
type Thresholds struct {
	CO2  float64 `json:"co2"`
	PM25 float64 `json:"pm25"`
	PM10 float64 `json:"pm10"`
	TVOC float64 `json:"tvoc"`
	HCHO float64 `json:"hcho"`
}

// SyncConfig configures Edge (router) <-> Hub (PC) data offloading, HA lease, and auto-purge.
type SyncConfig struct {
	Role               string `json:"role"`                  // "standalone" | "edge" | "hub"
	PeerURL            string `json:"peer_url"`              // edge: PC URL (optional); hub: router URL (e.g. http://192.168.1.1:8090)
	Token              string `json:"token"`                 // optional shared secret sent via X-AirMon-Token
	IntervalSec        int    `json:"interval_sec"`          // sync interval in seconds (default 60)
	HeartbeatSec       int    `json:"heartbeat_sec"`         // hub->edge heartbeat interval in seconds (default 10)
	LeaseTimeoutSec    int    `json:"lease_timeout_sec"`     // edge standby lease timeout before taking over polling (default 20)
	EdgeKeepHours      int    `json:"edge_keep_hours"`       // edge: hours of synced data to keep in RAM (default 24)
	EdgeMaxOfflineDays int    `json:"edge_max_offline_days"` // edge: safety cap in days for unsynced offline data (default 30)
	PurgeAfterSync     bool   `json:"purge_after_sync"`      // edge: trim synced data beyond EdgeKeepHours once PC confirms fsync
	KeepLocalHours     int    `json:"keep_local_hours"`      // legacy compatibility field
}

// Config holds the runtime configuration for AirMon.
type Config struct {
	DeviceHost       string     `json:"device_host"`
	DeviceID         string     `json:"device_id"`
	ListenAddr       string     `json:"listen_addr"`
	DataDir          string     `json:"data_dir"`
	PollIntervalSec  int        `json:"poll_interval_sec"`
	FlushIntervalMin int        `json:"flush_interval_min"`
	RetentionDays    int        `json:"retention_days"`
	AutoDiscover     bool       `json:"auto_discover"`
	Thresholds       Thresholds `json:"thresholds"`
	Sync             SyncConfig `json:"sync"`
}

// DefaultConfig returns sensible defaults for the BRY88AX151K sensor.
func DefaultConfig() Config {
	return Config{
		DeviceHost:       "192.168.1.100",
		DeviceID:         "",
		ListenAddr:       "0.0.0.0:8090",
		DataDir:          "data",
		PollIntervalSec:  5,
		FlushIntervalMin: 5,
		RetentionDays:    365,
		AutoDiscover:     true,
		Thresholds: Thresholds{
			CO2:  1000,
			PM25: 35,
			PM10: 50,
			TVOC: 300,
			HCHO: 0.08,
		},
		Sync: SyncConfig{
			Role:               "hub",
			PeerURL:            "",
			Token:              "",
			IntervalSec:        60,
			HeartbeatSec:       10,
			LeaseTimeoutSec:    20,
			EdgeKeepHours:      24,
			EdgeMaxOfflineDays: 30,
			PurgeAfterSync:     true,
			KeepLocalHours:     0,
		},
	}
}

// Normalize fills missing or invalid fields with safe defaults.
func (c *Config) Normalize() {
	def := DefaultConfig()
	if c.DeviceHost == "" {
		c.DeviceHost = def.DeviceHost
	}
	if c.DeviceID == "" {
		c.DeviceID = def.DeviceID
	}
	if c.ListenAddr == "" {
		c.ListenAddr = def.ListenAddr
	}
	if c.DataDir == "" {
		c.DataDir = def.DataDir
	}
	if c.PollIntervalSec < 2 {
		c.PollIntervalSec = def.PollIntervalSec
	}
	if c.FlushIntervalMin < 1 {
		c.FlushIntervalMin = def.FlushIntervalMin
	}
	if c.RetentionDays < 1 {
		c.RetentionDays = def.RetentionDays
	}
	if c.Thresholds.CO2 <= 0 {
		c.Thresholds.CO2 = def.Thresholds.CO2
	}
	if c.Thresholds.PM25 <= 0 {
		c.Thresholds.PM25 = def.Thresholds.PM25
	}
	if c.Thresholds.PM10 <= 0 {
		c.Thresholds.PM10 = def.Thresholds.PM10
	}
	if c.Thresholds.TVOC <= 0 {
		c.Thresholds.TVOC = def.Thresholds.TVOC
	}
	if c.Thresholds.HCHO <= 0 {
		c.Thresholds.HCHO = def.Thresholds.HCHO
	}
	switch c.Sync.Role {
	case "standalone", "edge", "hub":
	default:
		c.Sync.Role = def.Sync.Role
	}
	if c.Sync.IntervalSec < 10 {
		c.Sync.IntervalSec = def.Sync.IntervalSec
	}
	if c.Sync.HeartbeatSec < 5 {
		c.Sync.HeartbeatSec = def.Sync.HeartbeatSec
	}
	if c.Sync.LeaseTimeoutSec < 10 {
		c.Sync.LeaseTimeoutSec = def.Sync.LeaseTimeoutSec
	}
	if c.Sync.EdgeKeepHours < 1 {
		c.Sync.EdgeKeepHours = def.Sync.EdgeKeepHours
	}
	if c.Sync.EdgeMaxOfflineDays < 1 {
		c.Sync.EdgeMaxOfflineDays = def.Sync.EdgeMaxOfflineDays
	}
	if c.Sync.KeepLocalHours < 0 {
		c.Sync.KeepLocalHours = 0
	}
}

// Manager provides thread-safe access and atomic persistence for Config.
type Manager struct {
	mu      sync.RWMutex
	path    string
	baseDir string
	cfg     Config
}

// LoadOrCreate loads configuration from path, or creates a default config file if missing.
func LoadOrCreate(path string) (*Manager, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	m := &Manager{
		path:    absPath,
		baseDir: filepath.Dir(absPath),
		cfg:     DefaultConfig(),
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if err := m.saveLocked(); err != nil {
				return nil, err
			}
			return m, nil
		}
		return nil, err
	}

	var parsed Config
	// Start from defaults so omitted booleans like auto_discover keep default true if missing.
	parsed = DefaultConfig()
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	parsed.Normalize()
	m.cfg = parsed
	return m, nil
}

// Get returns a snapshot copy of the current configuration.
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// Path returns the configuration file path.
func (m *Manager) Path() string {
	return m.path
}

// ResolvedDataDir returns an absolute path for DataDir, resolving relative paths against config dir.
func (m *Manager) ResolvedDataDir() string {
	m.mu.RLock()
	dataDir := m.cfg.DataDir
	m.mu.RUnlock()
	if filepath.IsAbs(dataDir) {
		return dataDir
	}
	return filepath.Join(m.baseDir, dataDir)
}

// Update mutates the configuration under lock, normalizes it, and atomically writes to disk.
func (m *Manager) Update(fn func(*Config) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cfg
	if err := fn(&next); err != nil {
		return err
	}
	next.Normalize()
	m.cfg = next
	return m.saveLocked()
}

// SetDeviceHost updates DeviceHost if it changed and persists the config.
func (m *Manager) SetDeviceHost(host string) error {
	if host == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.DeviceHost == host {
		return nil
	}
	m.cfg.DeviceHost = host
	return m.saveLocked()
}

func (m *Manager) saveLocked() error {
	if err := os.MkdirAll(m.baseDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}
