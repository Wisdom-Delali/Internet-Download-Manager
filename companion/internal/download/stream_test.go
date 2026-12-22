package download

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildTestMedia uses ffmpeg to produce a short real video, then segments it
// into an HLS playlist. Synthetic bytes would prove the plumbing but not that
// the assembled output is a playable file, which is the whole point of the
// remux step.
func buildTestMedia(t *testing.T, dir string, seconds int) {
	t.Helper()
	if !HasFFmpeg() {
		t.Skip("ffmpeg is not installed; skipping the stream integration test")
	}
	src := filepath.Join(dir, "source.mp4")
	mk := exec.Command(FFmpegPath(),
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=320x240:rate=15:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", seconds),
		// A keyframe every second: HLS can only cut at keyframes, and the
		// default GOP would put the whole clip in one segment, which would not
		// exercise multi-segment assembly at all.
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-g", "15", "-keyint_min", "15", "-sc_threshold", "0",
		"-c:a", "aac", "-shortest", src)
	if out, err := mk.CombinedOutput(); err != nil {
		t.Skipf("could not build test media with ffmpeg: %v: %s", err, out)
	}

	seg := exec.Command(FFmpegPath(),
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", src, "-c", "copy",
		"-f", "hls", "-hls_time", "1", "-hls_list_size", "0",
		"-hls_segment_filename", filepath.Join(dir, "seg%03d.ts"),
		filepath.Join(dir, "index.m3u8"))
	if out, err := seg.CombinedOutput(); err != nil {
		t.Skipf("could not segment test media: %v: %s", err, out)
	}
}

// probeDuration reads the duration of a media file with ffprobe, which is how
// the test confirms the assembled output is genuinely playable and complete.
func probeDuration(t *testing.T, path string) float64 {
	t.Helper()
	ffprobe := strings.Replace(FFmpegPath(), "ffmpeg", "ffprobe", 1)
	if _, err := os.Stat(ffprobe); err != nil {
		if p, lookErr := exec.LookPath("ffprobe"); lookErr == nil {
			ffprobe = p
		} else {
			return -1
		}
	}
	out, err := exec.Command(ffprobe,
		"-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe failed on %s: %v", path, err)
	}
	var d float64
	fmt.Sscanf(strings.TrimSpace(string(out)), "%f", &d)
	return d
}

// TestHLSDownloadProducesPlayableFile is the end-to-end proof: a real HLS
// stream is served, downloaded, assembled and then verified to be a playable
// MP4 of the right length.
func TestHLSDownloadProducesPlayableFile(t *testing.T) {
	mediaDir := t.TempDir()
	buildTestMedia(t, mediaDir, 6)

	srv := httptest.NewServer(http.FileServer(http.Dir(mediaDir)))
	defer srv.Close()

	saveDir := t.TempDir()
	mgr := NewManager(nil)

	manifest, err := mgr.Client().ProbeStream(context.Background(), srv.URL+"/index.m3u8", nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if manifest.Refusal != "" {
		t.Fatalf("unexpected refusal: %s", manifest.Refusal)
	}
	playable := manifest.Playable()
	if len(playable) == 0 {
		t.Fatal("no playable renditions")
	}
	if len(playable[0].Segments) < 2 {
		t.Fatalf("expected several segments, got %d", len(playable[0].Segments))
	}

	snap, err := mgr.StartStream(context.Background(), StreamStartRequest{
		ID:          "hls-1",
		ManifestURL: srv.URL + "/index.m3u8",
		RenditionID: playable[0].ID,
		Filename:    "testclip",
		SaveDir:     saveDir,
		Connections: 4,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if snap.SegmentsTotal == 0 {
		t.Error("expected a segment count for progress")
	}

	final := waitTerminal(t, mgr, 120*time.Second)
	if final.State != StateCompleted {
		t.Fatalf("state = %s, error = %s", final.State, final.Error)
	}
	if !strings.HasSuffix(final.Dest, ".mp4") {
		t.Errorf("expected an mp4 output, got %s", final.Dest)
	}

	info, err := os.Stat(final.Dest)
	if err != nil {
		t.Fatalf("output missing: %v", err)
	}
	if info.Size() < 10_000 {
		t.Errorf("output is implausibly small: %d bytes", info.Size())
	}

	// The real check: the file is valid media of roughly the right length.
	if d := probeDuration(t, final.Dest); d >= 0 {
		if d < 5.0 || d > 7.0 {
			t.Errorf("assembled duration = %.2fs, want about 6s", d)
		}
	}

	// The working directory must be gone.
	if _, err := os.Stat(final.Dest + StreamSuffix); !os.IsNotExist(err) {
		t.Error("the stream working folder survived completion")
	}
}

// TestHLSDownloadResumesFromFetchedSegments pauses mid-stream and confirms the
// resume reuses what is already on disk rather than starting over.
func TestHLSDownloadResumesFromFetchedSegments(t *testing.T) {
	mediaDir := t.TempDir()
	buildTestMedia(t, mediaDir, 8)

	// Slow each segment so the pause lands partway through.
	fs := http.FileServer(http.Dir(mediaDir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			time.Sleep(250 * time.Millisecond)
		}
		fs.ServeHTTP(w, r)
	}))
	defer srv.Close()

	saveDir := t.TempDir()
	mgr := NewManager(nil)

	manifest, err := mgr.Client().ProbeStream(context.Background(), srv.URL+"/index.m3u8", nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	playable := manifest.Playable()

	if _, err := mgr.StartStream(context.Background(), StreamStartRequest{
		ID:          "hls-resume",
		ManifestURL: srv.URL + "/index.m3u8",
		RenditionID: playable[0].ID,
		Filename:    "resumable",
		SaveDir:     saveDir,
		Connections: 2,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}

	time.Sleep(600 * time.Millisecond)
	paused, err := mgr.Pause("hls-resume")
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if paused.State == StateCompleted {
		t.Skip("finished before the pause landed")
	}
	if paused.State != StatePaused {
		t.Fatalf("state after pause = %s (%s)", paused.State, paused.Error)
	}

	// Segments fetched before the pause must be on disk.
	workDir := paused.Dest + StreamSuffix
	before, _ := filepath.Glob(filepath.Join(workDir, "video-*.bin"))
	if len(before) == 0 {
		t.Fatal("no segments were kept, so the resume cannot reuse anything")
	}
	t.Logf("paused with %d segments fetched", len(before))

	if _, err := mgr.Resume("hls-resume"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	final := waitTerminal(t, mgr, 180*time.Second)
	if final.State != StateCompleted {
		t.Fatalf("after resume: state = %s, error = %s", final.State, final.Error)
	}
	if d := probeDuration(t, final.Dest); d >= 0 && (d < 7.0 || d > 9.0) {
		t.Errorf("resumed duration = %.2fs, want about 8s", d)
	}
}

// TestStreamCancelRemovesSegments confirms a cancelled stream leaves nothing.
func TestStreamCancelRemovesSegments(t *testing.T) {
	mediaDir := t.TempDir()
	buildTestMedia(t, mediaDir, 8)

	fs := http.FileServer(http.Dir(mediaDir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			time.Sleep(300 * time.Millisecond)
		}
		fs.ServeHTTP(w, r)
	}))
	defer srv.Close()

	saveDir := t.TempDir()
	mgr := NewManager(nil)
	manifest, err := mgr.Client().ProbeStream(context.Background(), srv.URL+"/index.m3u8", nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}

	if _, err := mgr.StartStream(context.Background(), StreamStartRequest{
		ID:          "hls-cancel",
		ManifestURL: srv.URL + "/index.m3u8",
		RenditionID: manifest.Playable()[0].ID,
		Filename:    "doomed",
		SaveDir:     saveDir,
		Connections: 2,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	snap, err := mgr.Cancel("hls-cancel")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if snap.State != StateCanceled {
		t.Fatalf("state = %s", snap.State)
	}
	left, _ := filepath.Glob(filepath.Join(saveDir, "*"))
	if len(left) != 0 {
		t.Errorf("cancel left files behind: %v", left)
	}
}

// TestStartStreamRefusesEncrypted makes sure the refusal reaches the caller
// rather than being swallowed into a failed download.
func TestStartStreamRefusesEncrypted(t *testing.T) {
	playlist := `#EXTM3U
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.test/k.bin"
#EXTINF:4.0,
seg0.ts
#EXT-X-ENDLIST`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, playlist)
	}))
	defer srv.Close()

	mgr := NewManager(nil)
	_, err := mgr.StartStream(context.Background(), StreamStartRequest{
		ID:          "enc",
		ManifestURL: srv.URL + "/index.m3u8",
		SaveDir:     t.TempDir(),
	})
	if err == nil {
		t.Fatal("an encrypted stream must be refused at start")
	}
	if !strings.Contains(err.Error(), "encrypted") {
		t.Errorf("error should explain the refusal, got %q", err)
	}
}

// TestEncryptedSegmentsAreNamedNotPassedToFFmpeg covers the case where
// segments download successfully but are unreadable. Without the structural
// check, ffmpeg reports "Output file does not contain any stream", which names
// the symptom and not the cause.
func TestEncryptedSegmentsAreNamedNotPassedToFFmpeg(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "video.raw")

	// Random bytes stand in for AES-128 encrypted transport-stream segments:
	// the right size, none of the structure.
	noise := make([]byte, 188*64)
	for i := range noise {
		noise[i] = byte((i*7919 + 13) % 251)
	}
	if err := os.WriteFile(path, noise, 0o644); err != nil {
		t.Fatal(err)
	}

	err := looksLikeMedia(path, "ts")
	if err == nil {
		t.Fatal("unreadable segments should be reported before remuxing")
	}
	if !strings.Contains(err.Error(), "encrypted") {
		t.Errorf("the message should name the likely cause, got: %v", err)
	}
}

// A genuine transport stream must pass the same check untouched.
func TestRealTransportStreamPassesTheCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "video.raw")

	packets := make([]byte, 188*64)
	for i := 0; i < len(packets); i += 188 {
		packets[i] = 0x47
	}
	if err := os.WriteFile(path, packets, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := looksLikeMedia(path, "ts"); err != nil {
		t.Errorf("a valid transport stream must pass: %v", err)
	}
}

func TestFragmentedMP4PassesTheCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "video.raw")
	body := append([]byte{0, 0, 0, 0x18}, []byte("ftypiso5")...)
	body = append(body, make([]byte, 400)...)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := looksLikeMedia(path, "mp4"); err != nil {
		t.Errorf("a fragmented MP4 must pass: %v", err)
	}
}
