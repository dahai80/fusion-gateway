// Package media is the gateway's authority over the fusion-shm anonymous
// shared-memory media plane (architecture/osagent-optim-1226.md §4): it
// owns ring creation, the active epoch and dead-worker reclaim. Media
// bindings load the fusion-shm C ABI at runtime via purego, so the
// gateway keeps its CGO_ENABLED=0 build policy.
package media

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

// GatewayEncoderWorker is the worker slot reserved for the gateway's own
// remote encoder (osagent-optim-1226.md §4 worker table).
const GatewayEncoderWorker = 31

// ErrNotStarted is returned when the media manager was never started or
// ring creation failed.
var ErrNotStarted = errors.New("media ring not started")

// Manager owns the gateway's media ring: creation at boot, epoch
// authority, and reclaim of dead workers on UDS EOF.
type Manager struct {
	mu     sync.Mutex
	ring   *Ring
	epoch  uint64
	slots  int
	stride int
}

// ManagerOptions configures NewManager.
type ManagerOptions struct {
	// Slots is the number of pool slots (video pool: 32 x 8 MiB).
	Slots int
	// Stride is the per-slot payload size in bytes (16 KiB multiple).
	Stride int
	// DylibPath overrides the fusion-shm dynamic library location
	// (defaults to the FUSION_SHM_DYLIB environment variable).
	DylibPath string
}

// NewManager validates options and returns an unstarted manager.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.Slots <= 0 || opts.Slots > 128 {
		return nil, fmt.Errorf("media: slots %d outside 1..128", opts.Slots)
	}
	if opts.Stride <= 0 || opts.Stride%16384 != 0 || opts.Stride > 8<<20 {
		return nil, fmt.Errorf("media: stride %d not a 16 KiB multiple within the video limit", opts.Stride)
	}
	return &Manager{slots: opts.Slots, stride: opts.Stride}, nil
}

// Start loads the fusion-shm library and creates the anonymous ring.
func (m *Manager) Start(dylibPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ring != nil {
		return errors.New("media: manager already started")
	}
	if err := loadLibrary(dylibPath); err != nil {
		return fmt.Errorf("media: load fusion-shm library: %w", err)
	}
	ring, err := createRing(m.slots, m.stride)
	if err != nil {
		return fmt.Errorf("media: create ring: %w", err)
	}
	m.ring = ring
	m.epoch = 1
	fd, _ := ring.Fd()
	slog.Info("media ring created", "slots", m.slots, "stride", m.stride, "epoch", m.epoch, "fd", fd)
	return nil
}

// Close frees the ring. The kernel reclaims the anonymous object when the
// last descriptor closes.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ring != nil {
		m.ring.Close()
		m.ring = nil
	}
}

// Epoch reports the current active epoch.
func (m *Manager) Epoch() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.epoch
}

// AdvanceEpoch moves the active epoch forward (monotonic). Every
// outstanding lease keyed below the new epoch expires.
func (m *Manager) AdvanceEpoch(epoch uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ring == nil {
		return ErrNotStarted
	}
	m.ring.AdvanceEpoch(epoch)
	if epoch > m.epoch {
		m.epoch = epoch
	}
	slog.Info("media epoch advanced", "epoch", m.epoch)
	return nil
}

// HandleWorkerEOF runs the §4 scavenger: when a worker's UDS connection
// hits EOF, clear every lease bit that worker still holds.
func (m *Manager) HandleWorkerEOF(worker uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ring == nil {
		return ErrNotStarted
	}
	m.ring.ReclaimDeadWorker(worker)
	slog.Info("media worker reclaimed after EOF", "worker", worker)
	return nil
}

// Status reports ring state for observability endpoints.
func (m *Manager) Status() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := map[string]any{
		"started": m.ring != nil,
		"slots":   m.slots,
		"stride":  m.stride,
		"epoch":   m.epoch,
	}
	if m.ring != nil {
		if fd, err := m.ring.Fd(); err == nil {
			status["fd"] = fd
		}
	}
	return status
}
