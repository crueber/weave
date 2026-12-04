package desktopupdate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// State is what survives a restart: when the last check ran, whether daily checks are enabled,
// any dismissed version, how the last check ended, and the newest release it found.
type State struct {
	LastCheckedAt    int64  `json:"lastCheckedAt"`
	Enabled          bool   `json:"enabled"`
	DismissedVersion string `json:"dismissedVersion,omitempty"`
	LastError        string `json:"lastError,omitempty"`
	Latest           *Found `json:"latest,omitempty"`
}

// Found is a newer release with this platform's asset and its checksum file (public URLs only).
type Found struct {
	Version     string    `json:"version"`
	PageURL     string    `json:"pageUrl"`
	PublishedAt time.Time `json:"publishedAt"`
	Kind        Kind      `json:"kind"`
	Asset       Asset     `json:"asset"`
	Sums        Asset     `json:"sums"`
	Sig         *Asset    `json:"sig,omitempty"`
}

// StateStore persists State.
type StateStore interface {
	Load() (State, error)
	Save(State) error
}

// DefaultStatePath returns <dataDir>/update-state.json.
func DefaultStatePath(dataDir string) string {
	return filepath.Join(dataDir, "update-state.json")
}

// FileState keeps State in a small JSON file (update-state.json in the data folder).
type FileState struct{ Path string }

type wireState struct {
	LastCheckedAt    int64  `json:"lastCheckedAt"`
	Enabled          *bool  `json:"enabled"`
	DismissedVersion string `json:"dismissedVersion,omitempty"`
	LastError        string `json:"lastError,omitempty"`
	Latest           *Found `json:"latest,omitempty"`
}

func (f FileState) Load() (State, error) {
	b, err := os.ReadFile(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return State{Enabled: true}, nil
	}
	if err != nil {
		return State{Enabled: true}, err
	}
	var w wireState
	if err := json.Unmarshal(b, &w); err != nil {
		return State{Enabled: true}, nil // a damaged file only costs one extra check
	}
	enabled := true
	if w.Enabled != nil {
		enabled = *w.Enabled
	}
	return State{
		LastCheckedAt:    w.LastCheckedAt,
		Enabled:          enabled,
		DismissedVersion: w.DismissedVersion,
		LastError:        w.LastError,
		Latest:           w.Latest,
	}, nil
}

// Save writes atomically (temp file + rename in the same folder).
func (f FileState) Save(s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(f.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".update-state-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, f.Path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// MemState is an in-memory StateStore for tests and fake modes.
type MemState struct {
	mu sync.Mutex
	S  State
}

// NewMemState returns a MemState with daily checks enabled by default.
func NewMemState() *MemState {
	return &MemState{S: State{Enabled: true}}
}

func (m *MemState) Load() (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.S, nil
}

func (m *MemState) Save(s State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.S = s
	return nil
}
