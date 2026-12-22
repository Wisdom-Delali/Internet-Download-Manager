package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// payload builds a deterministic pseudo-random body. Random content is used so
// a misordered or duplicated segment cannot accidentally still match.
func payload(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewSource(42))
	r.Read(b)
	return b
}

func sum(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// rangeServer serves content with full Range support via http.ServeContent.
func rangeServer(t *testing.T, name string, body []byte) *httptest.Server {
	t.Helper()
	modTime := time.Unix(1700000000, 0)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"test-etag-v1"`)
		http.ServeContent(w, r, name, modTime, bytes.NewReader(body))
	}))
}

// noRangeServer ignores Range entirely and always returns the whole body, which
// is what a surprising number of media hosts actually do.
func noRangeServer(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
}

func runToEnd(t *testing.T, mgr *Manager, req StartRequest) Snapshot {
	t.Helper()
	if _, err := mgr.Start(context.Background(), req); err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		list := mgr.List()
		if len(list) > 0 {
			switch list[0].State {
			case StateCompleted, StateError, StateCanceled:
				return list[0]
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("download did not reach a terminal state within 30s")
	return Snapshot{}
}

// TestSegmentedDownloadIsByteExact is the core guarantee: a file fetched as N
// parallel ranges must be identical to the original.
func TestSegmentedDownloadIsByteExact(t *testing.T) {
	body := payload(5 << 20) // 5 MiB, above the split threshold
	srv := rangeServer(t, "video.mp4", body)
	defer srv.Close()

	for _, conns := range []int{1, 2, 3, 8, 16} {
		t.Run(fmt.Sprintf("conns=%d", conns), func(t *testing.T) {
			dir := t.TempDir()
			mgr := NewManager(nil)
			snap := runToEnd(t, mgr, StartRequest{
				ID:          fmt.Sprintf("job-%d", conns),
				URL:         srv.URL + "/video.mp4",
				SaveDir:     dir,
				Connections: conns,
			})
			if snap.State != StateCompleted {
				t.Fatalf("state = %s, error = %s", snap.State, snap.Error)
			}
			got, err := os.ReadFile(snap.Dest)
			if err != nil {
				t.Fatalf("read result: %v", err)
			}
			if sum(got) != sum(body) {
				t.Fatalf("content mismatch: got %d bytes (%s), want %d bytes (%s)",
					len(got), sum(got)[:12], len(body), sum(body)[:12])
			}
			if conns > 1 && !snap.Segmented {
				t.Errorf("expected a segmented transfer with %d connections", conns)
			}
			// The part file and sidecar must be gone once published.
			if _, err := os.Stat(snap.Dest + PartSuffix); !os.IsNotExist(err) {
				t.Errorf("part file survived completion")
			}
			if _, err := os.Stat(snap.Dest + PartSuffix + ".json"); !os.IsNotExist(err) {
				t.Errorf("state sidecar survived completion")
			}
		})
	}
}

// TestFallbackWhenServerIgnoresRanges checks we detect the 200 and still
// produce a correct file instead of eight copies of the first chunk.
func TestFallbackWhenServerIgnoresRanges(t *testing.T) {
	body := payload(3 << 20)
	srv := noRangeServer(t, body)
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	snap := runToEnd(t, mgr, StartRequest{
		ID:          "fallback",
		URL:         srv.URL + "/clip.mp4",
		SaveDir:     dir,
		Connections: 8,
	})
	if snap.State != StateCompleted {
		t.Fatalf("state = %s, error = %s", snap.State, snap.Error)
	}
	if snap.Segmented {
		t.Error("must not segment a server that ignores Range")
	}
	if snap.Note == "" {
		t.Error("expected a note explaining why the transfer was not segmented")
	}
	got, _ := os.ReadFile(snap.Dest)
	if sum(got) != sum(body) {
		t.Fatalf("content mismatch: got %d bytes, want %d", len(got), len(body))
	}
}

// TestPauseResumeKeepsFileIntact exercises the resume path: pause mid-flight,
// confirm partial state is on disk, resume, confirm the result still matches.
// The server is rate limited so the pause reliably lands mid-transfer.
func TestPauseResumeKeepsFileIntact(t *testing.T) {
	body := payload(4 << 20)
	srv := throttledServer(t, func() ([]byte, string) { return body, `"stable-etag"` }, 2<<20)
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	if _, err := mgr.Start(context.Background(), StartRequest{
		ID:          "pausable",
		URL:         srv.URL + "/big.bin",
		SaveDir:     dir,
		Connections: 4,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Let a little data land in every segment, then stop.
	time.Sleep(400 * time.Millisecond)
	paused, err := mgr.Pause("pausable")
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if paused.State != StatePaused {
		t.Fatalf("state after pause = %s (error: %s)", paused.State, paused.Error)
	}

	statePath := filepath.Join(dir, "big.bin"+PartSuffix+".json")
	st, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("load state after pause: %v", err)
	}
	if st.Received() == 0 {
		t.Fatal("paused with zero bytes committed; cannot exercise resume")
	}
	if st.Received() >= st.Size {
		t.Fatal("paused after completion; the throttle is too fast for this test")
	}
	t.Logf("paused at %s of %s across %d segments",
		HumanBytes(st.Received()), HumanBytes(st.Size), len(st.Segments))

	// Every segment must sit within its own bounds.
	for i, seg := range st.Segments {
		if seg.Done < 0 || (seg.End >= 0 && seg.Start+seg.Done > seg.End+1) {
			t.Fatalf("segment %d out of bounds: %+v", i, seg)
		}
	}

	if _, err := mgr.Resume("pausable"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	final := waitTerminal(t, mgr, 60*time.Second)
	if final.State != StateCompleted {
		t.Fatalf("after resume: state = %s, error = %s", final.State, final.Error)
	}
	got, err := os.ReadFile(final.Dest)
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	if sum(got) != sum(body) {
		t.Fatalf("resumed file is corrupt: got %d bytes (%s), want %d (%s)",
			len(got), sum(got)[:12], len(body), sum(body)[:12])
	}
}

// TestRepeatedPauseResumeStillAssemblesCorrectly stresses the resume path by
// stopping and starting several times, which is where off-by-one errors in the
// segment offset bookkeeping surface.
func TestRepeatedPauseResumeStillAssemblesCorrectly(t *testing.T) {
	body := payload(4 << 20)
	srv := throttledServer(t, func() ([]byte, string) { return body, `"stable-etag"` }, 4<<20)
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	if _, err := mgr.Start(context.Background(), StartRequest{
		ID: "cycles", URL: srv.URL + "/cycle.bin", SaveDir: dir, Connections: 4,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}

	for i := 0; i < 3; i++ {
		time.Sleep(150 * time.Millisecond)
		snap, err := mgr.Pause("cycles")
		if err != nil {
			t.Fatalf("pause %d: %v", i, err)
		}
		if snap.State == StateCompleted {
			break
		}
		if snap.State != StatePaused {
			t.Fatalf("pause %d: state = %s, error = %s", i, snap.State, snap.Error)
		}
		if _, err := mgr.Resume("cycles"); err != nil {
			t.Fatalf("resume %d: %v", i, err)
		}
	}

	final := waitTerminal(t, mgr, 60*time.Second)
	if final.State != StateCompleted {
		t.Fatalf("state = %s, error = %s", final.State, final.Error)
	}
	got, _ := os.ReadFile(final.Dest)
	if sum(got) != sum(body) {
		t.Fatalf("file corrupt after repeated pause/resume: got %d bytes, want %d",
			len(got), len(body))
	}
}

// TestChangedSourceIsRejected makes sure a file that changes under us is
// detected rather than spliced together from two different versions.
func TestChangedSourceIsRejected(t *testing.T) {
	first := payload(4 << 20)
	second := payload(4<<20 + 4096)
	serveSecond := false

	srv := throttledServer(t, func() ([]byte, string) {
		if serveSecond {
			return second, `"v2"`
		}
		return first, `"v1"`
	}, 2<<20)
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	if _, err := mgr.Start(context.Background(), StartRequest{
		ID: "changing", URL: srv.URL + "/f.bin", SaveDir: dir, Connections: 4,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	snap, err := mgr.Pause("changing")
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if snap.State != StatePaused {
		t.Fatalf("state after pause = %s", snap.State)
	}

	// The resource is replaced while the download sits paused.
	serveSecond = true
	if _, err := mgr.Resume("changing"); err != nil {
		t.Fatalf("resume: %v", err)
	}

	final := waitTerminal(t, mgr, 30*time.Second)
	if final.State != StateError {
		t.Fatalf("expected an error when the source changed, got state = %s", final.State)
	}
	if !strings.Contains(final.Error, "changed") {
		t.Errorf("error should explain the source changed, got: %s", final.Error)
	}
	// A corrupt mixture must never be published.
	if _, err := os.Stat(filepath.Join(dir, "f.bin")); !os.IsNotExist(err) {
		t.Error("a file was published despite the source changing")
	}
}

// waitTerminal blocks until the first job reaches a terminal state.
func waitTerminal(t *testing.T, mgr *Manager, within time.Duration) Snapshot {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		list := mgr.List()
		if len(list) > 0 {
			switch list[0].State {
			case StateCompleted, StateError, StateCanceled:
				return list[0]
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no terminal state within %s", within)
	return Snapshot{}
}

func TestProbeReportsRangeSupport(t *testing.T) {
	body := payload(2 << 20)
	srv := rangeServer(t, "a.bin", body)
	defer srv.Close()
	noRange := noRangeServer(t, body)
	defer noRange.Close()

	c := NewClient(8)
	ctx := context.Background()

	p, err := c.ProbeURL(ctx, srv.URL+"/a.bin", nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !p.Segmentable {
		t.Errorf("range server should be segmentable, reason: %s", p.Reason)
	}
	if p.Size != int64(len(body)) {
		t.Errorf("size = %d, want %d", p.Size, len(body))
	}
	if p.Validator == "" {
		t.Error("expected a validator from the ETag")
	}

	p2, err := c.ProbeURL(ctx, noRange.URL+"/a.bin", nil)
	if err != nil {
		t.Fatalf("probe no-range: %v", err)
	}
	if p2.Segmentable {
		t.Error("a server that ignores Range must not be reported as segmentable")
	}
	if p2.Reason == "" {
		t.Error("expected a reason explaining why not")
	}
}

// TestSmallFileIsNotSegmented guards the threshold: splitting a tiny file costs
// more in round trips than it saves.
func TestSmallFileIsNotSegmented(t *testing.T) {
	body := payload(64 << 10)
	srv := rangeServer(t, "small.jpg", body)
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	snap := runToEnd(t, mgr, StartRequest{
		ID: "small", URL: srv.URL + "/small.jpg", SaveDir: dir, Connections: 8,
	})
	if snap.State != StateCompleted {
		t.Fatalf("state = %s, error = %s", snap.State, snap.Error)
	}
	if snap.Segmented {
		t.Error("a 64 KiB file should not be split")
	}
	got, _ := os.ReadFile(snap.Dest)
	if sum(got) != sum(body) {
		t.Error("small file content mismatch")
	}
}

// TestHeadersAreForwardedExceptTransportOnes verifies the credential-forwarding
// path works and that we do not clobber headers the transport must own.
func TestHeadersAreForwardedExceptTransportOnes(t *testing.T) {
	body := payload(2 << 20)
	var gotCookie, gotReferer, gotRange string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			gotCookie = r.Header.Get("Cookie")
		}
		if r.Header.Get("Referer") != "" {
			gotReferer = r.Header.Get("Referer")
		}
		if r.Header.Get("Range") != "" {
			gotRange = r.Header.Get("Range")
		}
		if r.Header.Get("Cookie") != "session=abc123" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("ETag", `"guarded"`)
		http.ServeContent(w, r, "guarded.mp4", time.Unix(1700000000, 0), bytes.NewReader(body))
	}))
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	snap := runToEnd(t, mgr, StartRequest{
		ID:      "guarded",
		URL:     srv.URL + "/guarded.mp4",
		SaveDir: dir,
		Headers: Headers{
			"Cookie":  "session=abc123",
			"Referer": "https://example.test/watch",
			// Must be ignored: the downloader owns these.
			"Range":           "bytes=0-99",
			"Host":            "evil.test",
			"Accept-Encoding": "gzip",
		},
		Connections: 4,
	})
	if snap.State != StateCompleted {
		t.Fatalf("state = %s, error = %s", snap.State, snap.Error)
	}
	if gotCookie != "session=abc123" {
		t.Errorf("cookie not forwarded, got %q", gotCookie)
	}
	if gotReferer != "https://example.test/watch" {
		t.Errorf("referer not forwarded, got %q", gotReferer)
	}
	if gotRange == "bytes=0-99" {
		t.Error("caller-supplied Range must not override the segment plan")
	}
	got, _ := os.ReadFile(snap.Dest)
	if sum(got) != sum(body) {
		t.Error("guarded file content mismatch")
	}
}

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		`..\..\Windows\System32\evil.exe`: "evil.exe",
		"../../etc/passwd":                "passwd",
		"movie.mp4":                       "movie.mp4",
		"bad:name?.mp4":                   "bad_name_.mp4",
		"CON.mp4":                         "_CON.mp4",
		"trailing...":                     "trailing",
		"":                                "download",
		"..":                              "download",
		"a/b/c.bin":                       "c.bin",
	}
	for in, want := range cases {
		if got := SanitizeFilename(in); got != want {
			t.Errorf("SanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("x", 400) + ".mp4"
	if got := SanitizeFilename(long); len(got) > 200 || !strings.HasSuffix(got, ".mp4") {
		t.Errorf("long name not truncated correctly: len=%d suffix=%q", len(got), filepath.Ext(got))
	}
}

func TestUniquePathAvoidsOverwrite(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(dest, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := UniquePath(dest)
	if err != nil {
		t.Fatal(err)
	}
	if got == dest {
		t.Fatal("UniquePath returned a path that already existed")
	}
	if filepath.Base(got) != "clip (1).mp4" {
		t.Errorf("got %q, want clip (1).mp4", filepath.Base(got))
	}
	if body, _ := os.ReadFile(dest); string(body) != "original" {
		t.Error("the existing file was modified")
	}
}

func TestPlanSegmentsCoversExactly(t *testing.T) {
	for _, size := range []int64{1, 1023, 1024, 100000, 5 << 20, 1<<30 + 7} {
		for _, n := range []int{1, 3, 8, 16} {
			segs := PlanSegments(size, n, true)
			var covered int64
			var prevEnd int64 = -1
			for _, s := range segs {
				if s.Start != prevEnd+1 {
					t.Fatalf("size=%d n=%d: gap or overlap at segment starting %d", size, n, s.Start)
				}
				covered += s.End - s.Start + 1
				prevEnd = s.End
			}
			if covered != size {
				t.Fatalf("size=%d n=%d: segments cover %d bytes", size, n, covered)
			}
			if prevEnd != size-1 {
				t.Fatalf("size=%d n=%d: last segment ends at %d", size, n, prevEnd)
			}
		}
	}
}

func TestCancelRemovesPartialData(t *testing.T) {
	body := payload(8 << 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"c"`)
		time.Sleep(200 * time.Millisecond)
		http.ServeContent(w, r, "c.bin", time.Unix(1700000000, 0), bytes.NewReader(body))
	}))
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	if _, err := mgr.Start(context.Background(), StartRequest{
		ID: "cancelme", URL: srv.URL + "/c.bin", SaveDir: dir, Connections: 4,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	snap, err := mgr.Cancel("cancelme")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if snap.State != StateCanceled {
		t.Fatalf("state = %s", snap.State)
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range leftovers {
		if strings.Contains(f, PartSuffix) {
			t.Errorf("cancel left partial data behind: %s", f)
		}
	}
}

// TestProbeBacksOffWhenRefererIsRejected reproduces hotlink protection: the
// server serves the file happily, but refuses any request carrying a Referer it
// does not recognise. Forwarding the tab's headers verbatim would turn a
// working download into a 403, so the probe must notice and retry without it.
func TestProbeBacksOffWhenRefererIsRejected(t *testing.T) {
	body := payload(3 << 20)
	var sawRefererOnTransfer bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ref := r.Header.Get("Referer"); ref != "" {
			if r.Header.Get("Range") != "bytes=0-0" {
				sawRefererOnTransfer = true
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("ETag", `"hotlink"`)
		http.ServeContent(w, r, "f.mp4", time.Unix(1700000000, 0), bytes.NewReader(body))
	}))
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	snap := runToEnd(t, mgr, StartRequest{
		ID:      "hotlink",
		URL:     srv.URL + "/f.mp4",
		SaveDir: dir,
		Headers: Headers{
			"Referer": "https://somewhere-else.test/page",
			"Cookie":  "session=keepme",
		},
		Connections: 4,
	})
	if snap.State != StateCompleted {
		t.Fatalf("state = %s, error = %s", snap.State, snap.Error)
	}
	if sawRefererOnTransfer {
		t.Error("the transfer resent the Referer the probe had to drop")
	}
	if snap.Note == "" {
		t.Error("the user should be told that headers were dropped to connect")
	}
	got, _ := os.ReadFile(snap.Dest)
	if sum(got) != sum(body) {
		t.Error("content mismatch after header backoff")
	}
}

// TestProbeKeepsCookiesWhenTheyAreWhatWorks is the other side of the backoff:
// a source that needs the cookie must not have it stripped.
func TestProbeKeepsCookiesWhenTheyAreWhatWorks(t *testing.T) {
	body := payload(3 << 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "session=secret" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("ETag", `"gated"`)
		http.ServeContent(w, r, "g.mp4", time.Unix(1700000000, 0), bytes.NewReader(body))
	}))
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	snap := runToEnd(t, mgr, StartRequest{
		ID:          "gated",
		URL:         srv.URL + "/g.mp4",
		SaveDir:     dir,
		Headers:     Headers{"Cookie": "session=secret"},
		Connections: 4,
	})
	if snap.State != StateCompleted {
		t.Fatalf("a cookie-gated source must still download: state = %s, error = %s",
			snap.State, snap.Error)
	}
	got, _ := os.ReadFile(snap.Dest)
	if sum(got) != sum(body) {
		t.Error("content mismatch on a cookie-gated source")
	}
}

// TestFailedDownloadLeavesNoLitter guards the case where a job fails before
// committing a byte: an empty part file would otherwise be adopted as a
// resumable download on the next start.
func TestFailedDownloadLeavesNoLitter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(nil)
	snap := runToEnd(t, mgr, StartRequest{
		ID: "doomed", URL: srv.URL + "/nope.mp4", SaveDir: dir, Connections: 4,
	})
	if snap.State != StateError {
		t.Fatalf("expected an error, got %s", snap.State)
	}
	entries, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(entries) != 0 {
		t.Errorf("a failed download left files behind: %v", entries)
	}
	// And nothing should be adoptable from that directory.
	if adopted := NewManager(nil).Adopt(dir); len(adopted) != 0 {
		t.Errorf("a failed download left an adoptable job: %+v", adopted)
	}
}
