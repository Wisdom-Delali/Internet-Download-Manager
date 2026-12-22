package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// Connection limits. Eight is the point past which most servers stop rewarding
// extra sockets, and sixteen is a ceiling that keeps us a well-behaved client.
const (
	DefaultConnections = 8
	MaxConnections     = 16
)

var ErrNotFound = errors.New("no such download")

// Manager owns every job and is the only thing the host layer talks to.
type Manager struct {
	mu     sync.Mutex
	jobs   map[string]*Job
	order  []string // insertion order, so the popup list is stable
	client *Client
	emit   func(Snapshot)
}

func NewManager(emit func(Snapshot)) *Manager {
	if emit == nil {
		emit = func(Snapshot) {}
	}
	return &Manager{
		jobs:   make(map[string]*Job),
		client: NewClient(MaxConnections),
		emit:   emit,
	}
}

func (m *Manager) Client() *Client { return m.client }

// StartRequest is what the extension sends to begin a download.
type StartRequest struct {
	ID          string  `json:"id"`
	URL         string  `json:"url"`
	Headers     Headers `json:"headers"`
	Filename    string  `json:"filename"`
	SaveDir     string  `json:"saveDir"`
	Connections int     `json:"connections"`
}

// Start probes the resource, plans its segments and begins transferring. The
// probe runs before the job is marked running so the popup can report "server
// does not support ranges" rather than silently downgrading.
func (m *Manager) Start(ctx context.Context, req StartRequest) (Snapshot, error) {
	if req.ID == "" {
		return Snapshot{}, errors.New("a download id is required")
	}
	m.mu.Lock()
	if _, exists := m.jobs[req.ID]; exists {
		m.mu.Unlock()
		return Snapshot{}, fmt.Errorf("download %s already exists", req.ID)
	}
	m.mu.Unlock()

	conns := req.Connections
	if conns < 1 {
		conns = DefaultConnections
	}
	if conns > MaxConnections {
		conns = MaxConnections
	}

	probe, err := m.client.ProbeURL(ctx, req.URL, req.Headers)
	if err != nil {
		return Snapshot{}, fmt.Errorf("cannot reach the source: %w", err)
	}

	name := req.Filename
	if name == "" {
		name = probe.Filename
	}
	name = SanitizeFilename(name)

	saveDir := req.SaveDir
	if saveDir == "" {
		saveDir = DefaultSaveDir()
	}
	if err := os.MkdirAll(saveDir, 0o755); err != nil {
		return Snapshot{}, fmt.Errorf("cannot use save folder %s: %w", saveDir, err)
	}
	dest := filepath.Join(saveDir, name)

	if !probe.Segmentable {
		conns = 1
	}

	// The transfer must reuse whatever header set the probe found acceptable,
	// not the original: if a Referer had to be dropped to get past hotlink
	// protection, sending it again would fail every segment.
	headers := probe.EffectiveHeaders
	if headers == nil {
		headers = req.Headers
	}

	st := &State{
		Version:     StateVersion,
		ID:          req.ID,
		URL:         probe.FinalURL,
		Dest:        dest,
		Size:        probe.Size,
		Validator:   probe.Validator,
		Connections: conns,
		Segments:    PlanSegments(probe.Size, conns, probe.Segmentable),
	}
	st.Connections = len(st.Segments)

	job := &Job{
		ID:       req.ID,
		URL:      probe.FinalURL,
		Headers:  headers,
		Dest:     dest,
		Filename: name,
		state:    StateQueued,
		probe:    probe,
		st:       st,
		done:     make(chan struct{}),
	}
	job.total.Store(probe.Size)

	if err := st.Save(); err != nil {
		return Snapshot{}, fmt.Errorf("cannot record download state: %w", err)
	}

	m.mu.Lock()
	m.jobs[job.ID] = job
	m.order = append(m.order, job.ID)
	m.mu.Unlock()

	runCtx, cancel := context.WithCancel(context.Background())
	job.cancel = cancel
	go job.run(runCtx, m.client, m.emit)

	return job.Snapshot(), nil
}

func (m *Manager) get(id string) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return nil, ErrNotFound
	}
	return j, nil
}

// Pause stops the transfer but keeps the part file and its sidecar, so Resume
// continues from the exact byte each segment reached.
func (m *Manager) Pause(id string) (Snapshot, error) {
	j, err := m.get(id)
	if err != nil {
		return Snapshot{}, err
	}
	if j.State() != StateRunning && j.State() != StateQueued {
		return j.Snapshot(), nil
	}
	j.setState(StatePaused, "")
	if j.cancel != nil {
		j.cancel()
	}
	<-j.done
	return j.Snapshot(), nil
}

// Resume restarts the workers for whichever segments are still short.
func (m *Manager) Resume(id string) (Snapshot, error) {
	j, err := m.get(id)
	if err != nil {
		return Snapshot{}, err
	}
	switch j.State() {
	case StatePaused, StateError:
	default:
		return j.Snapshot(), nil
	}

	j.mu.Lock()
	plan := j.plan
	if j.st == nil && plan == nil {
		j.mu.Unlock()
		return Snapshot{}, errors.New("this download has no saved state to resume from")
	}

	if plan != nil {
		// A stream resumes from the segment files already on disk, so the
		// counters are rebuilt from the working directory rather than kept.
		conns := plan.Connections
		if conns < 1 {
			conns = DefaultConnections
		}
		j.done = make(chan struct{})
		j.mu.Unlock()
		j.segsDone.Store(0)
		j.received.Store(0)

		runCtx, cancel := context.WithCancel(context.Background())
		j.cancel = cancel
		go j.runStream(runCtx, m.client, m.emit, conns)
		return j.Snapshot(), nil
	}

	// Recount from the sidecar rather than trusting the in-memory tally, which
	// may be ahead of what was durably written.
	var received int64
	for _, s := range j.st.Segments {
		received += s.Done
	}
	j.done = make(chan struct{})
	j.mu.Unlock()
	j.received.Store(received)

	runCtx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	go j.run(runCtx, m.client, m.emit)
	return j.Snapshot(), nil
}

// Cancel stops the transfer and deletes the partial data.
func (m *Manager) Cancel(id string) (Snapshot, error) {
	j, err := m.get(id)
	if err != nil {
		return Snapshot{}, err
	}
	prev := j.State()
	j.setState(StateCanceled, "")
	if prev == StateRunning || prev == StateQueued {
		if j.cancel != nil {
			j.cancel()
		}
		<-j.done
	} else {
		j.mu.Lock()
		st, plan := j.st, j.plan
		j.mu.Unlock()
		if st != nil {
			st.Discard()
		}
		if plan != nil {
			plan.discard()
		}
		j.received.Store(0)
		m.emit(j.Snapshot())
	}
	return j.Snapshot(), nil
}

// Retry re-runs a failed download. When the part file survived it resumes;
// when the source changed it starts over from zero.
func (m *Manager) Retry(ctx context.Context, id string) (Snapshot, error) {
	j, err := m.get(id)
	if err != nil {
		return Snapshot{}, err
	}
	j.mu.Lock()
	if j.plan != nil {
		// A stream keeps its fetched segments, so a retry is simply a resume.
		j.mu.Unlock()
		return m.Resume(id)
	}
	st := j.st
	hasPart := false
	if st != nil {
		if _, err := os.Stat(st.PartPath()); err == nil {
			hasPart = true
		}
	}
	url, headers, filename, dest := j.URL, j.Headers, j.Filename, j.Dest
	conns := DefaultConnections
	if st != nil {
		conns = st.Connections
	}
	j.mu.Unlock()

	if hasPart {
		return m.Resume(id)
	}

	// Nothing to resume from: discard the record and probe afresh.
	m.mu.Lock()
	delete(m.jobs, id)
	for i, v := range m.order {
		if v == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()

	return m.Start(ctx, StartRequest{
		ID:          id,
		URL:         url,
		Headers:     headers,
		Filename:    filename,
		SaveDir:     filepath.Dir(dest),
		Connections: conns,
	})
}

// Remove drops a terminal job from the list, deleting any partial data.
func (m *Manager) Remove(id string) error {
	j, err := m.get(id)
	if err != nil {
		return err
	}
	if j.State() == StateRunning || j.State() == StateQueued {
		if _, err := m.Cancel(id); err != nil {
			return err
		}
	}
	j.mu.Lock()
	if j.State() != StateCompleted {
		if j.st != nil {
			j.st.Discard()
		}
		if j.plan != nil {
			j.plan.discard()
		}
	}
	j.mu.Unlock()

	m.mu.Lock()
	delete(m.jobs, id)
	for i, v := range m.order {
		if v == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	return nil
}

// List returns every known job in insertion order.
func (m *Manager) List() []Snapshot {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	jobs := make([]*Job, 0, len(ids))
	for _, id := range ids {
		if j, ok := m.jobs[id]; ok {
			jobs = append(jobs, j)
		}
	}
	m.mu.Unlock()

	out := make([]Snapshot, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.Snapshot())
	}
	return out
}

// PauseAllRunning is used at shutdown so an interrupted session leaves
// resumable state behind instead of orphaned part files.
func (m *Manager) PauseAllRunning() {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	for _, id := range ids {
		if j, err := m.get(id); err == nil {
			if s := j.State(); s == StateRunning || s == StateQueued {
				_, _ = m.Pause(id)
			}
		}
	}
}

// Adopt rebuilds paused jobs from sidecars left in a save directory by an
// earlier run of the companion, so a browser restart does not lose progress.
func (m *Manager) Adopt(saveDir string) []Snapshot {
	entries, err := filepath.Glob(filepath.Join(saveDir, "*"+PartSuffix+".json"))
	if err != nil {
		return nil
	}
	sort.Strings(entries)

	var adopted []Snapshot
	for _, path := range entries {
		st, err := LoadState(path)
		if err != nil {
			continue
		}
		m.mu.Lock()
		_, exists := m.jobs[st.ID]
		m.mu.Unlock()
		if exists || st.ID == "" {
			continue
		}
		job := &Job{
			ID:       st.ID,
			URL:      st.URL,
			Dest:     st.Dest,
			Filename: filepath.Base(st.Dest),
			state:    StatePaused,
			st:       st,
			done:     make(chan struct{}),
		}
		close(job.done)
		job.received.Store(st.Received())
		job.total.Store(st.Size)

		m.mu.Lock()
		m.jobs[st.ID] = job
		m.order = append(m.order, st.ID)
		m.mu.Unlock()
		adopted = append(adopted, job.Snapshot())
	}
	return adopted
}
