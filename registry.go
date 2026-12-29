package portd

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
)

// ServiceEntry represents a registered service.
type ServiceEntry struct {
	Name         string    `json:"name"`
	Port         int       `json:"port"`
	Host         string    `json:"host"`
	StripPrefix  bool      `json:"strip_prefix"`
	HealthURI    string    `json:"health_uri,omitempty"`
	Healthy      bool      `json:"healthy"`
	RegisteredAt time.Time `json:"registered_at"`

	// Health check tracking (not persisted)
	FailCount int `json:"-"`
}

// Registry manages service registrations with thread-safe access and persistence.
type Registry struct {
	mu          sync.RWMutex
	services    map[string]*ServiceEntry
	persistFile string
	logger      *zap.Logger

	// saveMu keeps file writes in order, so that the last one to finish holds
	// the latest state.
	saveMu sync.Mutex
}

var (
	registriesMu sync.Mutex
	registries   = map[string]*Registry{}
)

func NewRegistry(persistFile string, logger *zap.Logger) *Registry {
	if persistFile == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "/tmp"
		}
		persistFile = filepath.Join(home, ".config", "portd", "registry.json")
	}
	return &Registry{
		services:    make(map[string]*ServiceEntry),
		persistFile: persistFile,
		logger:      logger,
	}
}

// OpenRegistry returns the process's registry for persistFile, reading the file
// only the first time. Every route change reloads Caddy's config and starts a new
// PortdApp; if each one read the file again, a reload could drop a change that
// was still being made, along with health state that is not in the file.
func OpenRegistry(persistFile string, logger *zap.Logger) *Registry {
	reg := NewRegistry(persistFile, logger)

	registriesMu.Lock()
	defer registriesMu.Unlock()

	if existing := registries[reg.persistFile]; existing != nil {
		existing.mu.Lock()
		existing.logger = logger
		existing.mu.Unlock()
		return existing
	}

	if err := reg.Load(); err != nil {
		// The next save replaces the file, so keep what could not be read.
		aside := fmt.Sprintf("%s.unreadable-%d", reg.persistFile, time.Now().Unix())
		logger.Error("failed to load persisted registry, starting empty",
			zap.String("kept_as", aside),
			zap.Error(err),
			zap.NamedError("keep_error", os.Rename(reg.persistFile, aside)),
		)
	}
	registries[reg.persistFile] = reg
	return reg
}

func (reg *Registry) Register(entry *ServiceEntry) {
	reg.mu.Lock()
	stored := *entry
	reg.services[entry.Name] = &stored
	reg.mu.Unlock()
	reg.persist()
}

// Refresh marks a registered service healthy and applies change to its entry. It
// returns the updated entry, or nil if the name is not registered.
func (reg *Registry) Refresh(name string, change func(entry *ServiceEntry)) *ServiceEntry {
	reg.mu.Lock()
	entry := reg.services[name]
	if entry == nil {
		reg.mu.Unlock()
		return nil
	}
	entry.Healthy = true
	entry.FailCount = 0
	change(entry)
	updated := *entry
	reg.mu.Unlock()
	reg.persist()
	return &updated
}

// portInUse reports whether something already holds host:port. Binding alone
// does not tell: macOS allows a bind to 127.0.0.1:port while another process
// listens on *:port, which is how container ports are forwarded to the host.
func portInUse(host string, port int) bool {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
	if err == nil {
		conn.Close()
		return true
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return true
	}
	listener.Close()
	return false
}

// AllocateAndRegister picks the lowest free port within [start, end], reserves
// it for entry, and stores the entry in the registry. A port is "free" if it is
// not already registered AND nothing holds it on host:port.
// The chosen port is written into entry.Port and returned. Returns an error if
// no port in the range is free.
func (reg *Registry) AllocateAndRegister(entry *ServiceEntry, host string, start, end int) (int, error) {
	reg.mu.Lock()

	used := make(map[int]bool, len(reg.services))
	for _, s := range reg.services {
		used[s.Port] = true
	}

	allocated := 0
	for p := start; p <= end; p++ {
		if used[p] {
			continue
		}
		if portInUse(host, p) {
			continue
		}
		allocated = p
		break
	}

	if allocated == 0 {
		reg.mu.Unlock()
		return 0, fmt.Errorf("no free port available in range %d-%d", start, end)
	}

	entry.Port = allocated
	stored := *entry
	reg.services[entry.Name] = &stored
	reg.mu.Unlock()

	reg.persist()
	return allocated, nil
}

func (reg *Registry) Deregister(name string) {
	reg.mu.Lock()
	delete(reg.services, name)
	reg.mu.Unlock()
	reg.persist()
}

// Get returns a copy of the named entry, or nil if it is not registered.
func (reg *Registry) Get(name string) *ServiceEntry {
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	entry := reg.services[name]
	if entry == nil {
		return nil
	}
	found := *entry
	return &found
}

// List returns copies of all entries, sorted by name.
func (reg *Registry) List() []*ServiceEntry {
	reg.mu.RLock()
	defer reg.mu.RUnlock()

	entries := make([]*ServiceEntry, 0, len(reg.services))
	for _, entry := range reg.services {
		listed := *entry
		entries = append(entries, &listed)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return entries
}

// SetHealthy records a health result, saving it only when the state changes.
func (reg *Registry) SetHealthy(name string, healthy bool) {
	reg.mu.Lock()
	entry, ok := reg.services[name]
	if !ok {
		reg.mu.Unlock()
		return
	}
	changed := entry.Healthy != healthy
	entry.Healthy = healthy
	if healthy {
		entry.FailCount = 0
	}
	reg.mu.Unlock()

	if changed {
		reg.persist()
	}
}

func (reg *Registry) IncrementFail(name string) int {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if entry, ok := reg.services[name]; ok {
		entry.FailCount++
		return entry.FailCount
	}
	return 0
}

func (reg *Registry) persist() {
	if err := reg.Save(); err != nil {
		reg.mu.RLock()
		logger := reg.logger
		reg.mu.RUnlock()
		logger.Warn("failed to persist registry", zap.Error(err))
	}
}

// Save writes the registry to a temporary file and renames it into place, so the
// persisted file is always one complete version.
func (reg *Registry) Save() error {
	reg.saveMu.Lock()
	defer reg.saveMu.Unlock()

	reg.mu.RLock()
	data, err := json.MarshalIndent(reg.services, "", "  ")
	reg.mu.RUnlock()
	if err != nil {
		return err
	}

	dir := filepath.Dir(reg.persistFile)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(reg.persistFile)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // already renamed away on success

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), reg.persistFile)
}

func (reg *Registry) Load() error {
	data, err := os.ReadFile(reg.persistFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var services map[string]*ServiceEntry
	if err := json.Unmarshal(data, &services); err != nil {
		return err
	}

	loaded := make(map[string]*ServiceEntry, len(services))
	for name, entry := range services {
		if entry != nil {
			loaded[name] = entry
		}
	}

	reg.mu.Lock()
	reg.services = loaded
	reg.mu.Unlock()

	reg.logger.Info("loaded persisted registry", zap.Int("count", len(loaded)))
	return nil
}
