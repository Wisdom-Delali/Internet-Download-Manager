// Command idmhost is the Windows companion for the IDM-alternative Chrome
// extension. Chrome launches it as a native messaging host and speaks JSON over
// stdin/stdout; it performs the segmented HTTP transfers the extension cannot.
//
// It also runs standalone for testing:
//
//	idmhost -probe <url>
//	idmhost -get <url> [-n 8] [-o <dir>]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Wisdom-Delali/Internet-Download-Manager/companion/internal/download"
	"github.com/Wisdom-Delali/Internet-Download-Manager/companion/internal/nm"
	"github.com/Wisdom-Delali/Internet-Download-Manager/companion/internal/store"
)

const version = "0.1.0"

// request is one message from the extension.
type request struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// response is the reply to a request. Every request gets exactly one.
type response struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// event is an unsolicited push: progress ticks and terminal transitions.
type event struct {
	Type     string            `json:"type"`
	Event    string            `json:"event"`
	Download download.Snapshot `json:"download"`
}

type host struct {
	port *nm.Port
	mgr  *download.Manager
	st   *store.Store
	seen map[string]string // job id -> last state, to record history once
}

func main() {
	probeURL := flag.String("probe", "", "probe a URL for range support and exit")
	checkURL := flag.String("check", "", "report whether a URL can be downloaded, and how")
	streamURL := flag.String("stream", "", "list the qualities of an HLS or DASH manifest and exit")
	getStream := flag.String("get-stream", "", "download an HLS or DASH manifest and exit")
	quality := flag.String("quality", "", "rendition id to download with -get-stream (default: best)")
	getURL := flag.String("get", "", "download a URL and exit")
	conns := flag.Int("n", download.DefaultConnections, "parallel connections")
	outDir := flag.String("o", "", "save directory (default: Downloads)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	switch {
	case *showVersion:
		fmt.Println("idmhost", version)
	case *probeURL != "":
		runProbe(*probeURL)
	case *getURL != "":
		runGet(*getURL, *conns, *outDir)
	case *checkURL != "":
		runCheck(*checkURL)
	case *streamURL != "":
		runStreamProbe(*streamURL)
	case *getStream != "":
		runGetStream(*getStream, *quality, *conns, *outDir)
	default:
		runHost()
	}
}

// runHost serves Chrome over stdio until the port closes.
func runHost() {
	// Anything written to stdout that is not a framed message corrupts the
	// stream, so logging goes to stderr, which Chrome captures separately.
	logf := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[idmhost] "+format+"\n", args...)
	}

	st, err := store.Open(download.DefaultSaveDir(), download.DefaultConnections)
	if err != nil {
		logf("cannot open data directory: %v", err)
		os.Exit(1)
	}

	port := nm.Stdio()
	h := &host{port: port, st: st, seen: map[string]string{}}
	h.mgr = download.NewManager(h.onUpdate)

	// Recover anything a previous session left paused in the save folder.
	if adopted := h.mgr.Adopt(st.Prefs().SaveDir); len(adopted) > 0 {
		logf("adopted %d unfinished download(s)", len(adopted))
	}

	// A console close or Ctrl-C should still leave resumable state on disk.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		h.mgr.PauseAllRunning()
		os.Exit(0)
	}()

	for {
		raw, err := port.Read()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				// Chrome disconnected: pause so nothing is lost, then exit.
				h.mgr.PauseAllRunning()
				return
			}
			logf("read error: %v", err)
			h.mgr.PauseAllRunning()
			return
		}

		var req request
		if err := json.Unmarshal(raw, &req); err != nil {
			_ = port.Write(response{OK: false, Error: "malformed request: " + err.Error()})
			continue
		}
		// Each request is handled on its own goroutine so a slow probe cannot
		// block pause or cancel arriving behind it.
		go h.handle(req)
	}
}

// onUpdate forwards a job change to the extension and records terminal states
// in history exactly once.
func (h *host) onUpdate(s download.Snapshot) {
	name := "progress"
	switch s.State {
	case download.StateCompleted, download.StateError, download.StateCanceled:
		name = "done"
	}

	if name == "done" && h.seen[s.ID] != s.State {
		h.seen[s.ID] = s.State
		_ = h.st.AddHistory(store.Entry{
			ID:        s.ID,
			URL:       s.URL,
			Filename:  s.Filename,
			Dest:      s.Dest,
			Size:      s.Received,
			State:     s.State,
			Error:     s.Error,
			Segmented: s.Segmented,
		})
	}
	_ = h.port.Write(event{Type: "event", Event: name, Download: s})
}

func (h *host) handle(req request) {
	timeout := 60 * time.Second
	if req.Type == "probeStream" || req.Type == "startStream" || req.Type == "check" {
		// A stream probe fetches the master playlist and then one media
		// playlist per variant, so it needs more room than a single request.
		timeout = 180 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	result, err := h.dispatch(ctx, req)
	if err != nil {
		_ = h.port.Write(response{ID: req.ID, OK: false, Error: err.Error()})
		return
	}
	_ = h.port.Write(response{ID: req.ID, OK: true, Result: result})
}

func (h *host) dispatch(ctx context.Context, req request) (any, error) {
	type idPayload struct {
		DownloadID string `json:"downloadId"`
	}
	decodeID := func() (string, error) {
		var p idPayload
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			return "", err
		}
		if p.DownloadID == "" {
			return "", errors.New("downloadId is required")
		}
		return p.DownloadID, nil
	}

	switch req.Type {
	case "ping":
		return map[string]any{
			"version":        version,
			"defaultSaveDir": download.DefaultSaveDir(),
			"maxConnections": download.MaxConnections,
			"hasFFmpeg":      download.HasFFmpeg(),
			"ffmpegPath":     download.FFmpegPath(),
		}, nil

	case "probe":
		var p struct {
			URL     string           `json:"url"`
			Headers download.Headers `json:"headers"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			return nil, err
		}
		if p.URL == "" {
			return nil, errors.New("url is required")
		}
		return h.mgr.Client().ProbeURL(ctx, p.URL, p.Headers)

	case "check":
		var p struct {
			URL     string           `json:"url"`
			Headers download.Headers `json:"headers"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			return nil, err
		}
		prefs := h.st.Prefs()
		if !prefs.ForwardCreds {
			p.Headers = stripCredentials(p.Headers)
		}
		return h.mgr.Check(ctx, p.URL, p.Headers)

	case "probeStream":
		var p struct {
			URL     string           `json:"url"`
			Headers download.Headers `json:"headers"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			return nil, err
		}
		if p.URL == "" {
			return nil, errors.New("url is required")
		}
		manifest, err := h.mgr.Client().ProbeStream(ctx, p.URL, p.Headers)
		if err != nil {
			return nil, err
		}
		// Playable renditions are returned separately so the popup does not
		// have to know that audio tracks exist to be paired, not chosen.
		return map[string]any{
			"manifest":   manifest,
			"renditions": manifest.Playable(),
			"hasFFmpeg":  download.HasFFmpeg(),
		}, nil

	case "startStream":
		var p download.StreamStartRequest
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			return nil, err
		}
		prefs := h.st.Prefs()
		if p.SaveDir == "" {
			p.SaveDir = prefs.SaveDir
		}
		if p.Connections == 0 {
			p.Connections = prefs.Connections
		}
		if !prefs.ForwardCreds {
			p.Headers = stripCredentials(p.Headers)
		}
		return h.mgr.StartStream(ctx, p)

	case "start":
		var p download.StartRequest
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			return nil, err
		}
		prefs := h.st.Prefs()
		if p.SaveDir == "" {
			p.SaveDir = prefs.SaveDir
		}
		if p.Connections == 0 {
			p.Connections = prefs.Connections
		}
		if !prefs.ForwardCreds {
			// The user opted out of sending the tab's credentials, so strip
			// everything that could carry one.
			p.Headers = stripCredentials(p.Headers)
		}
		return h.mgr.Start(ctx, p)

	case "pause":
		id, err := decodeID()
		if err != nil {
			return nil, err
		}
		return h.mgr.Pause(id)

	case "resume":
		id, err := decodeID()
		if err != nil {
			return nil, err
		}
		return h.mgr.Resume(id)

	case "cancel":
		id, err := decodeID()
		if err != nil {
			return nil, err
		}
		return h.mgr.Cancel(id)

	case "retry":
		id, err := decodeID()
		if err != nil {
			return nil, err
		}
		return h.mgr.Retry(ctx, id)

	case "remove":
		id, err := decodeID()
		if err != nil {
			return nil, err
		}
		return nil, h.mgr.Remove(id)

	case "list":
		return map[string]any{"downloads": h.mgr.List()}, nil

	case "history":
		return map[string]any{"history": h.st.History()}, nil

	case "clearHistory":
		return nil, h.st.ClearHistory()

	case "getPrefs":
		return h.st.Prefs(), nil

	case "setPrefs":
		var p store.Prefs
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			return nil, err
		}
		return h.st.SetPrefs(p, download.MaxConnections)

	case "reveal":
		var p struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			return nil, err
		}
		return nil, reveal(p.Path)

	default:
		return nil, fmt.Errorf("unknown request type %q", req.Type)
	}
}

// stripCredentials removes headers that carry identity, for the case where the
// user has turned credential forwarding off.
func stripCredentials(h download.Headers) download.Headers {
	out := download.Headers{}
	for k, v := range h {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "cookie", "authorization", "x-csrf-token", "x-xsrf-token":
			continue
		}
		out[k] = v
	}
	return out
}

// reveal opens Explorer with the file selected. The path is validated against
// the filesystem first: it is passed to a shell-adjacent program, so it must
// not be taken on trust from the extension.
func reveal(path string) error {
	if path == "" {
		return errors.New("path is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err != nil {
		return fmt.Errorf("file is no longer there: %w", err)
	}
	return exec.Command("explorer.exe", "/select,"+abs).Start()
}

func runProbe(url string) {
	c := download.NewClient(download.MaxConnections)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := c.ProbeURL(ctx, url, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe failed:", err)
		os.Exit(1)
	}
	body, _ := json.MarshalIndent(p, "", "  ")
	fmt.Println(string(body))
}

func runGet(url string, conns int, outDir string) {
	if outDir == "" {
		outDir = download.DefaultSaveDir()
	}
	mgr := download.NewManager(func(s download.Snapshot) {
		switch s.State {
		case download.StateRunning:
			fmt.Fprintf(os.Stderr, "\r%-40.40s %6.2f%%  %s/s  %s      ",
				s.Filename, s.Percent, download.HumanBytes(s.Speed), download.HumanBytes(s.Received))
		case download.StateCompleted:
			fmt.Fprintf(os.Stderr, "\rdone: %s (%s)%-30s\n", s.Dest, download.HumanBytes(s.Received), "")
		case download.StateError:
			fmt.Fprintf(os.Stderr, "\rerror: %s%-30s\n", s.Error, "")
		}
	})
	snap, err := mgr.Start(context.Background(), download.StartRequest{
		ID:          fmt.Sprintf("cli-%d", time.Now().UnixNano()),
		URL:         url,
		SaveDir:     outDir,
		Connections: conns,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "start failed:", err)
		os.Exit(1)
	}
	if !snap.Segmented {
		fmt.Fprintf(os.Stderr, "single connection: %s\n", snap.Note)
	} else {
		fmt.Fprintf(os.Stderr, "%d connections, %s\n", snap.Connections, download.HumanBytes(snap.Total))
	}
	for {
		time.Sleep(200 * time.Millisecond)
		list := mgr.List()
		if len(list) == 0 {
			return
		}
		switch list[0].State {
		case download.StateCompleted:
			return
		case download.StateError, download.StateCanceled:
			os.Exit(1)
		}
	}
}

// runStreamProbe lists what a manifest offers, which is the quickest way to
// see whether a page's stream is downloadable at all.
func runStreamProbe(url string) {
	c := download.NewClient(download.MaxConnections)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	manifest, err := c.ProbeStream(ctx, url, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe failed:", err)
		os.Exit(1)
	}
	fmt.Printf("format:   %s\n", manifest.Kind)
	if manifest.Refusal != "" {
		fmt.Printf("refused:  %s\n", manifest.Refusal)
		os.Exit(2)
	}
	if download.HasFFmpeg() {
		fmt.Printf("ffmpeg:   %s\n", download.FFmpegPath())
	} else {
		fmt.Printf("ffmpeg:   not found (output will be raw segments)\n")
	}
	fmt.Println("qualities:")
	for _, r := range manifest.Playable() {
		size := ""
		if r.EstimatedBytes > 0 {
			size = "  ~" + download.HumanBytes(r.EstimatedBytes)
		}
		audio := ""
		if r.AudioID != "" {
			audio = "  +audio"
		}
		fmt.Printf("  %-12s %-22s %4d segments  %6.1fs%s%s\n",
			r.ID, r.Label, len(r.Segments), r.Duration, size, audio)
	}
}

func runGetStream(url, quality string, conns int, outDir string) {
	if outDir == "" {
		outDir = download.DefaultSaveDir()
	}
	mgr := download.NewManager(func(s download.Snapshot) {
		switch {
		case s.Assembling:
			fmt.Fprintf(os.Stderr, "\rassembling...%-50s", "")
		case s.State == download.StateRunning:
			fmt.Fprintf(os.Stderr, "\r%-28.28s %4d/%-4d  %6.2f%%  %s/s      ",
				s.Filename, s.SegmentsDone, s.SegmentsTotal, s.Percent,
				download.HumanBytes(s.Speed))
		case s.State == download.StateCompleted:
			fmt.Fprintf(os.Stderr, "\rdone: %s (%s)%-30s\n",
				s.Dest, download.HumanBytes(s.Received), "")
		case s.State == download.StateError:
			fmt.Fprintf(os.Stderr, "\rerror: %s%-30s\n", s.Error, "")
		}
	})

	if _, err := mgr.StartStream(context.Background(), download.StreamStartRequest{
		ID:          fmt.Sprintf("cli-%d", time.Now().UnixNano()),
		ManifestURL: url,
		RenditionID: quality,
		SaveDir:     outDir,
		Connections: conns,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "start failed:", err)
		os.Exit(1)
	}

	for {
		time.Sleep(200 * time.Millisecond)
		list := mgr.List()
		if len(list) == 0 {
			return
		}
		switch list[0].State {
		case download.StateCompleted:
			return
		case download.StateError, download.StateCanceled:
			os.Exit(1)
		}
	}
}

// runCheck reports what a URL is and whether it can be fetched, which is the
// quickest way to answer "why will this not download?" without the browser.
func runCheck(url string) {
	mgr := download.NewManager(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	result, err := mgr.Check(ctx, url, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot check that URL:", err)
		os.Exit(1)
	}

	fmt.Printf("url:      %s\n", result.URL)
	if result.FinalURL != result.URL {
		fmt.Printf("resolved: %s\n", result.FinalURL)
	}
	fmt.Printf("kind:     %s\n", result.Kind)
	if result.ContentType != "" {
		fmt.Printf("type:     %s\n", result.ContentType)
	}
	fmt.Printf("verdict:  %s\n", result.Summary)
	if result.Detail != "" {
		fmt.Printf("note:     %s\n", result.Detail)
	}

	switch result.Kind {
	case "file":
		if f := result.File; f != nil {
			fmt.Printf("size:     %s\n", download.HumanBytes(f.Size))
			fmt.Printf("ranges:   %v\n", f.Segmentable)
			fmt.Printf("resume:   %v\n", f.Resumable)
			fmt.Printf("name:     %s\n", f.Filename)
		}
	case "stream":
		for _, r := range result.Renditions {
			size := ""
			if r.EstimatedBytes > 0 {
				size = "  ~" + download.HumanBytes(r.EstimatedBytes)
			}
			audio := ""
			if r.AudioID != "" {
				audio = "  +audio"
			}
			fmt.Printf("  %-12s %-22s %4d segments%s%s\n",
				r.ID, r.Label, len(r.Segments), size, audio)
		}
	}

	if !result.Downloadable {
		os.Exit(2)
	}
}
