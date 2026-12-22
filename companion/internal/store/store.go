// Package store persists preferences and completed-download history outside the
// extension, so they survive the extension being reloaded and are available to
// the companion when it starts cold.
package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Prefs are the user-adjustable settings.
type Prefs struct {
	SaveDir       string `json:"saveDir"`
	Connections   int    `json:"connections"`
	MaxHistory    int    `json:"maxHistory"`
	AskEachTime   bool   `json:"askEachTime"`
	ForwardCreds  bool   `json:"forwardCreds"`
	NotifyOnDone  bool   `json:"notifyOnDone"`
	SchemaVersion int    `json:"schemaVersion"`
}

// Entry is one finished (or failed) download, kept for the history list.
type Entry struct {
	ID         string    `json:"id"`
	URL        string    `json:"url"`
	Filename   string    `json:"filename"`
	Dest       string    `json:"dest"`
	Size       int64     `json:"size"`
	State      string    `json:"state"`
	Error      string    `json:"error,omitempty"`
	Segmented  bool      `json:"segmented"`
	PageURL    string    `json:"pageUrl,omitempty"`
	FinishedAt time.Time `json:"finishedAt"`
}

// Store guards a prefs file and a history file in the companion's data dir.
type Store struct {
	mu      sync.Mutex
	dir     string
	prefs   Prefs
	history []Entry
}

// Dir is %LOCALAPPDATA%\idm-companion on Windows, or an equivalent under the
// home directory elsewhere.
func Dir() string {
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		return filepath.Join(base, "idm-companion")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".idm-companion"
	}
	return filepath.Join(home, ".idm-companion")
}

func (s *Store) prefsPath() string   { return filepath.Join(s.dir, "prefs.json") }
func (s *Store) historyPath() string { return filepath.Join(s.dir, "history.json") }

// Open loads existing data, falling back to defaults when a file is absent or
// unreadable. A corrupt file is replaced rather than treated as fatal: losing
// history should never stop the user downloading.
func Open(defaultSaveDir string, defaultConnections int) (*Store, error) {
	s := &Store{dir: Dir()}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	s.prefs = Prefs{
		SaveDir:       defaultSaveDir,
		Connections:   defaultConnections,
		MaxHistory:    500,
		ForwardCreds:  true,
		NotifyOnDone:  true,
		SchemaVersion: 1,
	}
	if body, err := os.ReadFile(s.prefsPath()); err == nil {
		var p Prefs
		if json.Unmarshal(body, &p) == nil {
			if p.SaveDir != "" {
				s.prefs.SaveDir = p.SaveDir
			}
			if p.Connections > 0 {
				s.prefs.Connections = p.Connections
			}
			if p.MaxHistory > 0 {
				s.prefs.MaxHistory = p.MaxHistory
			}
			s.prefs.AskEachTime = p.AskEachTime
			s.prefs.ForwardCreds = p.ForwardCreds
			s.prefs.NotifyOnDone = p.NotifyOnDone
		}
	}
	if body, err := os.ReadFile(s.historyPath()); err == nil {
		_ = json.Unmarshal(body, &s.history)
	}
	return s, nil
}

func (s *Store) Prefs() Prefs {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prefs
}

// SetPrefs applies a partial update and clamps the connection count to the
// range the downloader accepts.
func (s *Store) SetPrefs(in Prefs, maxConnections int) (Prefs, error) {
	s.mu.Lock()
	if in.SaveDir != "" {
		s.prefs.SaveDir = in.SaveDir
	}
	if in.Connections > 0 {
		c := in.Connections
		if c > maxConnections {
			c = maxConnections
		}
		s.prefs.Connections = c
	}
	if in.MaxHistory > 0 {
		s.prefs.MaxHistory = in.MaxHistory
	}
	s.prefs.AskEachTime = in.AskEachTime
	s.prefs.ForwardCreds = in.ForwardCreds
	s.prefs.NotifyOnDone = in.NotifyOnDone
	out := s.prefs
	s.mu.Unlock()
	return out, s.writeJSON(s.prefsPath(), out)
}

func (s *Store) History() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, len(s.history))
	copy(out, s.history)
	return out
}

// AddHistory records a terminal download, newest first, replacing any earlier
// entry with the same id so a retry does not appear twice.
func (s *Store) AddHistory(e Entry) error {
	s.mu.Lock()
	e.FinishedAt = time.Now()
	filtered := s.history[:0]
	for _, old := range s.history {
		if old.ID != e.ID {
			filtered = append(filtered, old)
		}
	}
	s.history = append([]Entry{e}, filtered...)
	if max := s.prefs.MaxHistory; max > 0 && len(s.history) > max {
		s.history = s.history[:max]
	}
	snapshot := make([]Entry, len(s.history))
	copy(snapshot, s.history)
	s.mu.Unlock()
	return s.writeJSON(s.historyPath(), snapshot)
}

func (s *Store) ClearHistory() error {
	s.mu.Lock()
	s.history = nil
	s.mu.Unlock()
	return s.writeJSON(s.historyPath(), []Entry{})
}

// writeJSON persists via a temp file and rename so a crash cannot leave a
// half-written file that fails to parse on the next start.
func (s *Store) writeJSON(path string, v any) error {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(body); err != nil {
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
	_ = os.Remove(path)
	return os.Rename(name, path)
}
