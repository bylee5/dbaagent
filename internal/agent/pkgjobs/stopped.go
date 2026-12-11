package pkgjobs

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Stopped records the programs a service job stopped on purpose (docs/server-edit.md 4.4),
// in a file in the agent's state directory so it survives restarts. The inventory reports
// them, the controller then raises no alert for them, and backups of a stopped engine are
// skipped. A nil *Stopped records nothing.
type Stopped struct {
	Path string
	mu   sync.Mutex
}

// NewStopped keeps the record in dir/stopped.json.
func NewStopped(dir string) *Stopped { return &Stopped{Path: filepath.Join(dir, "stopped.json")} }

func (s *Stopped) load() map[string]time.Time {
	m := map[string]time.Time{}
	b, err := os.ReadFile(s.Path)
	if err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func (s *Stopped) save(m map[string]time.Time) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

// Set records program as stopped.
func (s *Stopped) Set(program string) error {
	if s == nil {
		return errors.New("no state directory for stopped services")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.load()
	m[program] = time.Now().UTC()
	return s.save(m)
}

// Clear forgets program.
func (s *Stopped) Clear(program string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.load()
	if _, ok := m[program]; !ok {
		return nil
	}
	delete(m, program)
	return s.save(m)
}

// Has reports whether program was stopped on purpose.
func (s *Stopped) Has(program string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.load()[program]
	return ok
}

// List returns the stopped programs, sorted.
func (s *Stopped) List() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.load() {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
