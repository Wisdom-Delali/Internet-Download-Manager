package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// State values reported to the extension.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StatePaused    = "paused"
	StateCompleted = "completed"
	StateError     = "error"
	StateCanceled  = "canceled"
)

// stallTimeout is how long a segment may go without delivering a single byte
// before it is treated as dead and retried. A global client timeout cannot be
// used for this, since a legitimate multi-hour download would trip it.
const stallTimeout = 60 * time.Second

// segmentRetries is the per-segment attempt budget for transient failures
// (reset connections, 5xx, stalls). Range requests make retrying cheap: a
// retry resumes from the byte after the last one committed to disk.
const segmentRetries = 5

// ErrSourceChanged means the server answered a conditional range request with
// the whole body, which tells us the resource has changed since the part file
// was written. Continuing would splice two different files together.
var ErrSourceChanged = errors.New("the file on the server changed while the download was paused")

// Job is one download in flight or at rest.
type Job struct {
	ID       string
	URL      string
	Headers  Headers
	Dest     string
	Filename string

	mu     sync.Mutex
	state  string
	errMsg string
	probe  *Probe
	st     *State

	// plan is set instead of st for a stream download, which is addressed as
	// an ordered list of segments rather than byte ranges over one resource.
	plan       *streamPlan
	streamNote string

	received atomic.Int64
	speed    atomic.Int64 // bytes per second, smoothed
	total    atomic.Int64

	// Segment counters for stream downloads. A stream's total size is not
	// known until it is fetched, so progress is measured in segments, which is
	// both accurate and honest.
	segsDone   atomic.Int64
	segsTotal  atomic.Int64
	assembling atomic.Bool

	cancel  context.CancelFunc
	done    chan struct{}
	started time.Time
}

// Snapshot is the serialisable view of a job sent to the extension.
type Snapshot struct {
	ID          string  `json:"id"`
	URL         string  `json:"url"`
	Filename    string  `json:"filename"`
	Dest        string  `json:"dest"`
	State       string  `json:"state"`
	Error       string  `json:"error,omitempty"`
	Received    int64   `json:"received"`
	Total       int64   `json:"total"`
	Speed       int64   `json:"speed"`
	Connections int     `json:"connections"`
	Segmented   bool    `json:"segmented"`
	Percent     float64 `json:"percent"`
	ETASeconds  int64   `json:"etaSeconds"`
	// Stream downloads only: progress measured in segments.
	SegmentsDone  int64 `json:"segmentsDone,omitempty"`
	SegmentsTotal int64 `json:"segmentsTotal,omitempty"`
	// Assembling is true while segments are being joined and remuxed, which
	// happens after the last byte arrives and can take a visible moment.
	Assembling bool   `json:"assembling,omitempty"`
	Note       string `json:"note,omitempty"`
}

func (j *Job) Snapshot() Snapshot {
	j.mu.Lock()
	state, errMsg, st, pr := j.state, j.errMsg, j.st, j.probe
	j.mu.Unlock()

	s := Snapshot{
		ID:       j.ID,
		URL:      j.URL,
		Filename: j.Filename,
		Dest:     j.Dest,
		State:    state,
		Error:    errMsg,
		Received: j.received.Load(),
		Total:    j.total.Load(),
		Speed:    j.speed.Load(),
	}
	if st != nil {
		s.Connections = st.Connections
		s.Segmented = len(st.Segments) > 1
	}

	if total := j.segsTotal.Load(); total > 0 {
		// A stream: report progress by segments fetched. Its byte total is an
		// estimate from the manifest's bitrate, so measuring against it would
		// drift past 100% or stop short.
		done := j.segsDone.Load()
		s.SegmentsDone, s.SegmentsTotal = done, total
		s.Percent = float64(done) / float64(total) * 100
		s.Segmented = true
		s.Note = j.streamNote
		if j.assembling.Load() {
			s.Assembling = true
			s.Percent = 100
		}
		if s.Speed > 0 && s.Total > s.Received {
			s.ETASeconds = (s.Total - s.Received) / s.Speed
		} else {
			s.ETASeconds = -1
		}
		return s
	}
	if pr != nil {
		// Two separate things are worth saying, and either can apply on its
		// own: why the transfer is not split, and which headers had to be
		// dropped before the server would answer. The second matters even on a
		// fast segmented download, because it explains why a signed-in source
		// may have come back as its public version.
		var notes []string
		if pr.Tried != "" {
			notes = append(notes, "connected "+pr.Tried)
		}
		if pr.Reason != "" && !s.Segmented {
			notes = append(notes, pr.Reason)
		}
		s.Note = strings.Join(notes, "; ")
	}
	if s.Total > 0 {
		s.Percent = float64(s.Received) / float64(s.Total) * 100
		if sp := s.Speed; sp > 0 {
			s.ETASeconds = (s.Total - s.Received) / sp
		} else {
			s.ETASeconds = -1
		}
	} else {
		s.Percent = -1
		s.ETASeconds = -1
	}
	return s
}

func (j *Job) setState(state, errMsg string) {
	j.mu.Lock()
	j.state, j.errMsg = state, errMsg
	j.mu.Unlock()
}

func (j *Job) State() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state
}

// run executes the job to a terminal state. It is the single writer of the
// part file: every segment worker writes through WriteAt at its own offset, so
// no two workers ever touch the same byte.
func (j *Job) run(ctx context.Context, c *Client, emit func(Snapshot)) {
	defer close(j.done)

	st := j.st
	f, err := os.OpenFile(st.PartPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		j.finish(StateError, fmt.Sprintf("cannot open %s: %v", st.PartPath(), err), emit)
		return
	}

	// Preallocate so a full disk is discovered now rather than at 90%.
	if st.Size > 0 {
		if err := f.Truncate(st.Size); err != nil {
			f.Close()
			j.finish(StateError, fmt.Sprintf("cannot reserve %s on disk: %v", HumanBytes(st.Size), err), emit)
			return
		}
	}

	j.setState(StateRunning, "")
	j.started = time.Now()
	emit(j.Snapshot())

	// Progress reporting and periodic state flushes run on one ticker so the
	// extension sees smooth movement without a message per chunk read.
	stop := make(chan struct{})
	var ticker sync.WaitGroup
	ticker.Add(1)
	go func() {
		defer ticker.Done()
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		last, lastAt := j.received.Load(), time.Now()
		flushedAt := time.Now()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				cur := j.received.Load()
				if dt := now.Sub(lastAt).Seconds(); dt > 0 {
					inst := int64(float64(cur-last) / dt)
					prev := j.speed.Load()
					// Exponential smoothing keeps the readout steady while
					// still reacting to a genuine change in throughput.
					j.speed.Store((prev*2 + inst) / 3)
				}
				last, lastAt = cur, now
				if now.Sub(flushedAt) >= 2*time.Second {
					j.mu.Lock()
					_ = st.Save()
					j.mu.Unlock()
					flushedAt = now
				}
				emit(j.Snapshot())
			}
		}
	}()

	var wg sync.WaitGroup
	errs := make([]error, len(st.Segments))
	for i := range st.Segments {
		if st.Segments[i].Complete() {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = j.runSegment(ctx, c, f, idx)
		}(i)
	}
	wg.Wait()

	close(stop)
	ticker.Wait()
	j.speed.Store(0)

	syncErr := f.Sync()
	closeErr := f.Close()

	j.mu.Lock()
	_ = st.Save()
	j.mu.Unlock()

	// A cancelled context is a pause or a cancel, not a failure. Which one is
	// decided by the manager, which set the state before cancelling.
	if ctx.Err() != nil {
		switch j.State() {
		case StateCanceled:
			st.Discard()
			j.finish(StateCanceled, "", emit)
		default:
			j.finish(StatePaused, "", emit)
		}
		return
	}

	for _, err := range errs {
		if err != nil {
			if errors.Is(err, ErrSourceChanged) {
				st.Discard()
				j.received.Store(0)
				j.finish(StateError, err.Error()+" — retry to start it again", emit)
				return
			}
			// A failure that committed no bytes has nothing to resume from, so
			// its empty part file and sidecar are litter. Left in place they
			// would also be adopted as a resumable job on the next start.
			if j.received.Load() == 0 {
				st.Discard()
			}
			j.finish(StateError, err.Error(), emit)
			return
		}
	}
	if syncErr != nil {
		j.finish(StateError, fmt.Sprintf("cannot flush to disk: %v", syncErr), emit)
		return
	}
	if closeErr != nil {
		j.finish(StateError, fmt.Sprintf("cannot close file: %v", closeErr), emit)
		return
	}

	// Verify the byte count before publishing the file. Finishing short means
	// the server lied about the size or a segment silently truncated.
	if st.Size > 0 && j.received.Load() != st.Size {
		j.finish(StateError, fmt.Sprintf("incomplete: got %s of %s",
			HumanBytes(j.received.Load()), HumanBytes(st.Size)), emit)
		return
	}

	final, err := publish(st.PartPath(), j.Dest)
	if err != nil {
		j.finish(StateError, fmt.Sprintf("cannot save to %s: %v", j.Dest, err), emit)
		return
	}
	j.mu.Lock()
	j.Dest = final
	j.mu.Unlock()
	_ = os.Remove(st.StatePath())
	j.finish(StateCompleted, "", emit)
}

func (j *Job) finish(state, errMsg string, emit func(Snapshot)) {
	j.setState(state, errMsg)
	emit(j.Snapshot())
}

// runSegment fetches one range, retrying transient failures. Each attempt
// resumes at the first byte not yet committed, so a retry never refetches
// work already on disk.
func (j *Job) runSegment(ctx context.Context, c *Client, f *os.File, idx int) error {
	var lastErr error
	for attempt := 0; attempt < segmentRetries; attempt++ {
		if ctx.Err() != nil {
			return nil
		}
		if attempt > 0 {
			backoff := time.Duration(1<<uint(attempt-1)) * time.Second
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
		}
		err := j.attemptSegment(ctx, c, f, idx)
		if err == nil {
			return nil
		}
		// A changed source can never be fixed by retrying the same range.
		if errors.Is(err, ErrSourceChanged) || errors.Is(err, errFatal) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("segment %d failed after %d attempts: %w", idx, segmentRetries, lastErr)
}

var errFatal = errors.New("fatal")

func (j *Job) attemptSegment(ctx context.Context, c *Client, f *os.File, idx int) error {
	j.mu.Lock()
	st := j.st
	seg := st.Segments[idx]
	validator := st.Validator
	size := st.Size
	j.mu.Unlock()

	offset := seg.Start + seg.Done
	if seg.End >= 0 && offset > seg.End {
		return nil
	}

	segCtx, cancelSeg := context.WithCancel(ctx)
	defer cancelSeg()

	req, err := c.newRequest(segCtx, j.URL, j.Headers)
	if err != nil {
		return fmt.Errorf("%w: %v", errFatal, err)
	}
	req.Header.Set("Accept-Encoding", "identity")

	// A ranged request is issued whenever we know where to resume. The
	// conditional If-Range makes the server fall back to a 200 full body if the
	// resource changed, which we detect below instead of corrupting the file.
	ranged := seg.End >= 0 || offset > 0
	if ranged {
		if seg.End >= 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, seg.End))
		} else {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		if validator != "" {
			req.Header.Set("If-Range", validator)
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		// Guard against a server that returns a different total than the one
		// the plan was built from: the segment boundaries would be wrong.
		if total, ok := totalFromContentRange(resp.Header.Get("Content-Range")); ok && size > 0 && total != size {
			return fmt.Errorf("%w: size changed from %d to %d", ErrSourceChanged, size, total)
		}
	case http.StatusOK:
		if ranged && offset > 0 {
			// We asked to resume and were handed the whole file instead.
			return fmt.Errorf("%w (server ignored If-Range)", ErrSourceChanged)
		}
		// Unranged first attempt on an unknown-size resource: expected.
	case http.StatusForbidden, http.StatusUnauthorized, http.StatusNotFound, http.StatusGone:
		return fmt.Errorf("%w: HTTP %d %s", errFatal, resp.StatusCode, http.StatusText(resp.StatusCode))
	default:
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	// Watchdog: any read that commits bytes bumps the clock. If nothing lands
	// for stallTimeout the segment context is cancelled and the attempt retried.
	var lastRead atomic.Int64
	lastRead.Store(time.Now().UnixNano())
	watchdogDone := make(chan struct{})
	defer close(watchdogDone)
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-watchdogDone:
				return
			case <-segCtx.Done():
				return
			case <-t.C:
				if time.Since(time.Unix(0, lastRead.Load())) > stallTimeout {
					cancelSeg()
					return
				}
			}
		}
	}()

	buf := make([]byte, 128*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			lastRead.Store(time.Now().UnixNano())

			j.mu.Lock()
			cur := st.Segments[idx]
			writeAt := cur.Start + cur.Done
			// Never write past the segment's own range, even if the server
			// sends more than was asked for.
			if cur.End >= 0 {
				if room := cur.End - writeAt + 1; int64(n) > room {
					n = int(room)
				}
			}
			j.mu.Unlock()

			if n > 0 {
				if _, err := f.WriteAt(buf[:n], writeAt); err != nil {
					return fmt.Errorf("%w: write failed at offset %d: %v", errFatal, writeAt, err)
				}
				j.mu.Lock()
				st.Segments[idx].Done += int64(n)
				j.mu.Unlock()
				j.received.Add(int64(n))
			}

			j.mu.Lock()
			finished := st.Segments[idx].Complete()
			j.mu.Unlock()
			if finished {
				return nil
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			if segCtx.Err() != nil && ctx.Err() == nil {
				return errors.New("transfer stalled for 60s")
			}
			if ctx.Err() != nil {
				return nil
			}
			return readErr
		}
	}

	// A clean EOF on an open-ended segment means the resource ended here.
	j.mu.Lock()
	if st.Segments[idx].End < 0 {
		end := st.Segments[idx].Start + st.Segments[idx].Done - 1
		st.Segments[idx].End = end
		if st.Size <= 0 {
			st.Size = end + 1
			j.total.Store(st.Size)
		}
	}
	short := !st.Segments[idx].Complete()
	remaining := st.Segments[idx].Remaining()
	j.mu.Unlock()

	if short {
		return fmt.Errorf("connection closed with %s of segment %d still missing",
			HumanBytes(remaining), idx)
	}
	return nil
}
