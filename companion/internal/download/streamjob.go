package download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wisdom-Delali/Internet-Download-Manager/companion/internal/stream"
)

// StreamSuffix names the working directory that holds a stream's segments
// while it downloads. It sits beside the destination so pausing and resuming
// across a restart needs no separate bookkeeping: a segment file on disk is
// the record that it was fetched.
const StreamSuffix = ".idmstream"

// segmentRetriesStream is per segment. Streams consist of many small requests,
// and a CDN dropping one of several hundred is routine.
const segmentRetriesStream = 4

// streamPlan is the sidecar describing what is being downloaded, so a resumed
// job does not need to re-fetch and re-parse the manifest.
type streamPlan struct {
	Version     int              `json:"version"`
	ID          string           `json:"id"`
	ManifestURL string           `json:"manifestUrl"`
	Dest        string           `json:"dest"`
	Video       streamTrackPlan  `json:"video"`
	Audio       *streamTrackPlan `json:"audio,omitempty"`
	Remux       bool             `json:"remux"`
	Connections int              `json:"connections"`
	Created     time.Time        `json:"created"`
}

type streamTrackPlan struct {
	Label     string           `json:"label"`
	Container string           `json:"container"`
	InitURL   string           `json:"initUrl,omitempty"`
	InitRange string           `json:"initRange,omitempty"`
	Segments  []stream.Segment `json:"segments"`
}

func (p *streamPlan) workDir() string { return p.Dest + StreamSuffix }

func (p *streamPlan) planPath() string {
	return filepath.Join(p.workDir(), "plan.json")
}

func (p *streamPlan) save() error {
	if err := os.MkdirAll(p.workDir(), 0o755); err != nil {
		return err
	}
	body, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.planPath() + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	_ = os.Remove(p.planPath())
	return os.Rename(tmp, p.planPath())
}

func (p *streamPlan) discard() {
	_ = os.RemoveAll(p.workDir())
}

// totalSegments counts every file that must be fetched, init segments
// included, so progress reflects actual work.
func (p *streamPlan) totalSegments() int {
	n := len(p.Video.Segments)
	if p.Video.InitURL != "" {
		n++
	}
	if p.Audio != nil {
		n += len(p.Audio.Segments)
		if p.Audio.InitURL != "" {
			n++
		}
	}
	return n
}

// ProbeStream fetches and parses a manifest, returning the renditions on
// offer. Errors here are about reaching the manifest; a manifest that is
// readable but undownloadable comes back with Refusal set.
func (c *Client) ProbeStream(ctx context.Context, manifestURL string, hdr Headers) (*stream.Manifest, error) {
	body, finalURL, err := c.fetchText(ctx, manifestURL, hdr, 8<<20)
	if err != nil {
		return nil, err
	}

	fetchMedia := func(u string) (string, error) {
		text, _, err := c.fetchText(ctx, u, hdr, 8<<20)
		return text, err
	}

	switch detectManifest(body, finalURL) {
	case stream.KindHLS:
		return stream.ParseHLS(body, finalURL, fetchMedia)
	case stream.KindDASH:
		return stream.ParseDASH(body, finalURL)
	default:
		return nil, fmt.Errorf("this does not look like an HLS or DASH manifest")
	}
}

// detectManifest identifies the format from the content, falling back to the
// URL. Content is checked first because a manifest is frequently served from a
// URL with no useful extension.
func detectManifest(body, url string) stream.Kind {
	trimmed := strings.TrimSpace(body)
	switch {
	case strings.HasPrefix(trimmed, "#EXTM3U"):
		return stream.KindHLS
	case strings.HasPrefix(trimmed, "<?xml"), strings.HasPrefix(trimmed, "<MPD"):
		if strings.Contains(trimmed, "<MPD") {
			return stream.KindDASH
		}
	}
	lower := strings.ToLower(url)
	switch {
	case strings.Contains(lower, ".m3u8"):
		return stream.KindHLS
	case strings.Contains(lower, ".mpd"):
		return stream.KindDASH
	}
	return ""
}

// fetchText retrieves a small text resource such as a manifest, with a cap so
// a mislabelled video URL cannot be pulled into memory.
func (c *Client) fetchText(ctx context.Context, rawURL string, hdr Headers, limit int64) (string, string, error) {
	req, err := c.newRequest(ctx, rawURL, hdr)
	if err != nil {
		return "", "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("the manifest returned HTTP %d %s",
			resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return "", "", err
	}
	return string(body), resp.Request.URL.String(), nil
}

// StreamStartRequest begins a stream download for a chosen rendition.
type StreamStartRequest struct {
	ID          string  `json:"id"`
	ManifestURL string  `json:"manifestUrl"`
	RenditionID string  `json:"renditionId"`
	Headers     Headers `json:"headers"`
	Filename    string  `json:"filename"`
	SaveDir     string  `json:"saveDir"`
	Connections int     `json:"connections"`
}

// StartStream probes the manifest, resolves the chosen rendition and its
// paired audio, then downloads every segment.
func (m *Manager) StartStream(ctx context.Context, req StreamStartRequest) (Snapshot, error) {
	if req.ID == "" {
		return Snapshot{}, fmt.Errorf("a download id is required")
	}
	m.mu.Lock()
	_, exists := m.jobs[req.ID]
	m.mu.Unlock()
	if exists {
		return Snapshot{}, fmt.Errorf("download %s already exists", req.ID)
	}

	manifest, err := m.client.ProbeStream(ctx, req.ManifestURL, req.Headers)
	if err != nil {
		return Snapshot{}, err
	}
	if manifest.Refusal != "" {
		return Snapshot{}, fmt.Errorf("%s", manifest.Refusal)
	}

	rendition, ok := manifest.Rendition(req.RenditionID)
	if !ok {
		// Fall back to the best available rather than failing, since a
		// manifest can be re-generated between listing and starting.
		playable := manifest.Playable()
		if len(playable) == 0 {
			return Snapshot{}, fmt.Errorf("this manifest offers nothing downloadable")
		}
		rendition = &playable[0]
	}
	if len(rendition.Segments) == 0 {
		return Snapshot{}, fmt.Errorf("the selected quality lists no segments")
	}

	conns := req.Connections
	if conns < 1 {
		conns = DefaultConnections
	}
	if conns > MaxConnections {
		conns = MaxConnections
	}

	saveDir := req.SaveDir
	if saveDir == "" {
		saveDir = DefaultSaveDir()
	}
	if err := os.MkdirAll(saveDir, 0o755); err != nil {
		return Snapshot{}, fmt.Errorf("cannot use save folder %s: %w", saveDir, err)
	}

	useFFmpeg := HasFFmpeg()
	name := streamFilename(req.Filename, rendition, useFFmpeg)
	dest := filepath.Join(saveDir, name)

	plan := &streamPlan{
		Version:     1,
		ID:          req.ID,
		ManifestURL: req.ManifestURL,
		Dest:        dest,
		Remux:       useFFmpeg,
		Connections: conns,
		Created:     time.Now(),
		Video: streamTrackPlan{
			Label:     rendition.Label,
			Container: rendition.Container,
			InitURL:   rendition.InitURL,
			InitRange: rendition.InitRange,
			Segments:  rendition.Segments,
		},
	}

	// A video-only rendition needs its paired audio, and muxing the two
	// requires ffmpeg. Without it the audio cannot be joined, so the user is
	// told rather than handed a silent video.
	if rendition.AudioID != "" {
		audio, ok := manifest.Rendition(rendition.AudioID)
		if ok && len(audio.Segments) > 0 {
			if !useFFmpeg {
				return Snapshot{}, fmt.Errorf(
					"this stream keeps video and audio separate, which needs ffmpeg to combine. " +
						"Install ffmpeg and try again, or pick a quality that includes audio")
			}
			plan.Audio = &streamTrackPlan{
				Label:     audio.Label,
				Container: audio.Container,
				InitURL:   audio.InitURL,
				InitRange: audio.InitRange,
				Segments:  audio.Segments,
			}
		}
	}

	if err := plan.save(); err != nil {
		return Snapshot{}, fmt.Errorf("cannot record the download plan: %w", err)
	}

	job := &Job{
		ID:       req.ID,
		URL:      req.ManifestURL,
		Headers:  req.Headers,
		Dest:     dest,
		Filename: name,
		state:    StateQueued,
		plan:     plan,
		done:     make(chan struct{}),
	}
	job.segsTotal.Store(int64(plan.totalSegments()))
	job.total.Store(rendition.EstimatedBytes)
	job.streamNote = streamNote(rendition, plan, useFFmpeg, conns)

	m.mu.Lock()
	m.jobs[job.ID] = job
	m.order = append(m.order, job.ID)
	m.mu.Unlock()

	runCtx, cancel := context.WithCancel(context.Background())
	job.cancel = cancel
	go job.runStream(runCtx, m.client, m.emit, conns)

	return job.Snapshot(), nil
}

func streamNote(r *stream.Rendition, plan *streamPlan, useFFmpeg bool, conns int) string {
	parts := []string{fmt.Sprintf("%s, %d segments", r.Label, plan.totalSegments())}
	if plan.Audio != nil {
		parts = append(parts, "separate audio track")
	}
	if !useFFmpeg {
		parts = append(parts, "ffmpeg not found, saving raw segments")
	}
	parts = append(parts, fmt.Sprintf("%d connections", conns))
	return strings.Join(parts, " \u00b7 ")
}

// streamFilename derives a name and the extension the output will actually
// have, which depends on whether ffmpeg is available to remux.
func streamFilename(requested string, r *stream.Rendition, useFFmpeg bool) string {
	base := strings.TrimSpace(requested)
	if base == "" {
		base = "stream"
	}
	// Drop a manifest extension that would be wrong on the output.
	for _, ext := range []string{".m3u8", ".mpd", ".m3u"} {
		base = strings.TrimSuffix(base, ext)
	}
	base = strings.TrimSuffix(base, filepath.Ext(base))
	if base == "" {
		base = "stream"
	}
	if r.Height > 0 {
		base = fmt.Sprintf("%s %dp", base, r.Height)
	}

	ext := ".mp4"
	if !useFFmpeg {
		if r.Container == "ts" {
			ext = ".ts"
		}
	}
	return SanitizeFilename(base + ext)
}

// runStream downloads every segment of the plan, then assembles the output.
func (j *Job) runStream(ctx context.Context, c *Client, emit func(Snapshot), conns int) {
	defer close(j.done)

	plan := j.plan
	if err := os.MkdirAll(plan.workDir(), 0o755); err != nil {
		j.finish(StateError, fmt.Sprintf("cannot create the working folder: %v", err), emit)
		return
	}

	j.setState(StateRunning, "")
	j.started = time.Now()
	emit(j.Snapshot())

	stop := make(chan struct{})
	var ticker sync.WaitGroup
	ticker.Add(1)
	go func() {
		defer ticker.Done()
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		last, lastAt := j.received.Load(), time.Now()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				cur := j.received.Load()
				if dt := now.Sub(lastAt).Seconds(); dt > 0 {
					inst := int64(float64(cur-last) / dt)
					j.speed.Store((j.speed.Load()*2 + inst) / 3)
				}
				last, lastAt = cur, now
				emit(j.Snapshot())
			}
		}
	}()

	videoErr := j.fetchTrack(ctx, c, "video", &plan.Video, conns)
	var audioErr error
	if videoErr == nil && ctx.Err() == nil && plan.Audio != nil {
		audioErr = j.fetchTrack(ctx, c, "audio", plan.Audio, conns)
	}

	close(stop)
	ticker.Wait()
	j.speed.Store(0)

	if ctx.Err() != nil {
		if j.State() == StateCanceled {
			plan.discard()
			j.finish(StateCanceled, "", emit)
		} else {
			j.finish(StatePaused, "", emit)
		}
		return
	}
	for _, err := range []error{videoErr, audioErr} {
		if err != nil {
			j.finish(StateError, err.Error(), emit)
			return
		}
	}

	// Assembly can take a moment on a long video; say so rather than appearing
	// to stall at 100%.
	j.setState(StateRunning, "")
	j.assembling.Store(true)
	emit(j.Snapshot())

	final, err := j.assemble(ctx, plan)
	j.assembling.Store(false)
	if err != nil {
		j.finish(StateError, err.Error(), emit)
		return
	}

	j.mu.Lock()
	j.Dest = final
	j.Filename = filepath.Base(final)
	j.mu.Unlock()

	plan.discard()
	j.finish(StateCompleted, "", emit)
}

// fetchTrack downloads every segment of one track with a bounded worker pool.
// A segment already on disk is skipped, which is what makes a stream download
// resumable across a pause or a restart.
func (j *Job) fetchTrack(ctx context.Context, c *Client, kind string, track *streamTrackPlan, conns int) error {
	type task struct {
		index int
		seg   stream.Segment
	}

	tasks := make([]task, 0, len(track.Segments)+1)
	if track.InitURL != "" {
		tasks = append(tasks, task{index: -1, seg: stream.Segment{URL: track.InitURL, ByteRange: track.InitRange}})
	}
	for i, s := range track.Segments {
		tasks = append(tasks, task{index: i, seg: s})
	}

	queue := make(chan task)
	var wg sync.WaitGroup
	var firstErr atomic.Value

	worker := func() {
		defer wg.Done()
		for t := range queue {
			if ctx.Err() != nil {
				return
			}
			if _, loaded := firstErr.Load().(error); loaded {
				return
			}
			path := segmentPath(j.plan.workDir(), kind, t.index)
			if info, err := os.Stat(path); err == nil && info.Size() > 0 {
				// Already fetched by an earlier run.
				j.received.Add(info.Size())
				j.segsDone.Add(1)
				continue
			}
			if err := j.fetchSegment(ctx, c, t.seg, path); err != nil {
				if ctx.Err() == nil {
					firstErr.CompareAndSwap(nil, err)
				}
				return
			}
			j.segsDone.Add(1)
		}
	}

	for i := 0; i < conns; i++ {
		wg.Add(1)
		go worker()
	}

feed:
	for _, t := range tasks {
		select {
		case <-ctx.Done():
			break feed
		case queue <- t:
		}
		if _, bad := firstErr.Load().(error); bad {
			break
		}
	}
	close(queue)
	wg.Wait()

	if err, ok := firstErr.Load().(error); ok && err != nil {
		return fmt.Errorf("%s track: %w", kind, err)
	}
	return nil
}

// fetchSegment downloads one segment to a temp file and renames it into place,
// so a partially written segment is never mistaken for a complete one.
func (j *Job) fetchSegment(ctx context.Context, c *Client, seg stream.Segment, path string) error {
	var lastErr error
	for attempt := 0; attempt < segmentRetriesStream; attempt++ {
		if ctx.Err() != nil {
			return nil
		}
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}

		n, err := j.fetchSegmentOnce(ctx, c, seg, path)
		if err == nil {
			j.received.Add(n)
			return nil
		}
		lastErr = err
	}
	return fmt.Errorf("segment %s failed after %d attempts: %w",
		filepath.Base(path), segmentRetriesStream, lastErr)
}

func (j *Job) fetchSegmentOnce(ctx context.Context, c *Client, seg stream.Segment, path string) (int64, error) {
	req, err := c.newRequest(ctx, seg.URL, j.Headers)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if seg.ByteRange != "" {
		req.Header.Set("Range", "bytes="+seg.ByteRange)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(tmp)
		return 0, copyErr
	}
	if closeErr != nil {
		os.Remove(tmp)
		return 0, closeErr
	}
	if n == 0 {
		os.Remove(tmp)
		return 0, fmt.Errorf("the server returned an empty segment")
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	return n, nil
}

// segmentPath names a segment file. Init segments use index -1 and sort first
// by virtue of being concatenated first, not by name.
func segmentPath(dir, kind string, index int) string {
	if index < 0 {
		return filepath.Join(dir, kind+"-init.bin")
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%06d.bin", kind, index))
}

// assemble concatenates each track in order, then remuxes to MP4 when ffmpeg
// is available. Concatenation must follow the manifest's order exactly;
// sorting by filename would be wrong past 999999 segments and is not relied on.
func (j *Job) assemble(ctx context.Context, plan *streamPlan) (string, error) {
	videoRaw := filepath.Join(plan.workDir(), "video.raw")
	if err := concatTrack(plan.workDir(), "video", &plan.Video, videoRaw); err != nil {
		return "", err
	}

	// Checked before handing anything to ffmpeg: encrypted segments are random
	// bytes, and the failure is far clearer here than three layers down.
	if err := looksLikeMedia(videoRaw, plan.Video.Container); err != nil {
		return "", err
	}

	audioRaw := ""
	if plan.Audio != nil {
		audioRaw = filepath.Join(plan.workDir(), "audio.raw")
		if err := concatTrack(plan.workDir(), "audio", plan.Audio, audioRaw); err != nil {
			return "", err
		}
	}

	if !plan.Remux {
		// No ffmpeg: publish the concatenated track as it is. This plays in
		// VLC and most players, and can be converted later.
		final, err := UniquePath(plan.Dest)
		if err != nil {
			return "", err
		}
		if err := os.Remove(final); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		if err := os.Rename(videoRaw, final); err != nil {
			return "", err
		}
		return final, nil
	}

	final, err := UniquePath(plan.Dest)
	if err != nil {
		return "", err
	}
	// UniquePath creates the file to reserve the name; ffmpeg needs to write
	// it itself, and -y lets it overwrite the empty placeholder.
	if err := remux(ctx, videoRaw, audioRaw, final); err != nil {
		os.Remove(final)
		return "", err
	}
	if info, err := os.Stat(final); err != nil || info.Size() == 0 {
		os.Remove(final)
		return "", fmt.Errorf("the assembled file came out empty")
	}
	return final, nil
}

func concatTrack(dir, kind string, track *streamTrackPlan, dest string) error {
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()

	write := func(path string) error {
		in, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("a downloaded segment is missing: %w", err)
		}
		defer in.Close()
		_, err = io.Copy(out, in)
		return err
	}

	if track.InitURL != "" {
		if err := write(segmentPath(dir, kind, -1)); err != nil {
			return err
		}
	}
	for i := range track.Segments {
		if err := write(segmentPath(dir, kind, i)); err != nil {
			return err
		}
	}
	return out.Sync()
}

// looksLikeMedia makes a cheap structural check on assembled segments before
// remuxing them.
//
// An MPEG transport stream is a run of 188-byte packets each starting with the
// sync byte 0x47, and a fragmented MP4 begins with a box header. Encrypted
// segments satisfy neither, because without the key they are random bytes. The
// check exists so that case is named plainly rather than surfacing as an
// obscure ffmpeg message after a long download.
func looksLikeMedia(path, container string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("cannot read the assembled segments: %w", err)
	}
	defer f.Close()

	head := make([]byte, 16*188)
	n, err := io.ReadFull(f, head)
	if err != nil && n == 0 {
		return fmt.Errorf("the downloaded segments are empty")
	}
	head = head[:n]

	if container == "mp4" {
		// Every MP4 box is a 4-byte length followed by a 4-character type, and
		// a fragmented stream starts with ftyp, styp, moof or sidx.
		if n >= 8 {
			switch string(head[4:8]) {
			case "ftyp", "styp", "moof", "sidx", "moov", "free", "skip":
				return nil
			}
		}
		return errNotMedia
	}

	// Transport stream: require the sync byte at the start of several packets.
	if n < 188*2 {
		return nil // Too short to judge; let ffmpeg decide.
	}
	good := 0
	checks := 0
	for off := 0; off+1 <= len(head); off += 188 {
		checks++
		if head[off] == 0x47 {
			good++
		}
	}
	if checks > 0 && good*2 < checks {
		return errNotMedia
	}
	return nil
}

var errNotMedia = errors.New(
	"the downloaded segments are not readable audio or video. That usually " +
		"means the stream is encrypted, so its segments cannot be assembled " +
		"without the key, which this tool does not retrieve")
