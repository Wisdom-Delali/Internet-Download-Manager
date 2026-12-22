package download

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func checkURL(t *testing.T, url string) *CheckResult {
	t.Helper()
	r, err := NewManager(nil).Check(context.Background(), url, nil)
	if err != nil {
		t.Fatalf("check(%s): %v", url, err)
	}
	return r
}

func TestCheckIdentifiesADirectFile(t *testing.T) {
	body := payload(4 << 20)
	srv := rangeServer(t, "movie.mp4", body)
	defer srv.Close()

	r := checkURL(t, srv.URL+"/movie.mp4")
	if r.Kind != "file" {
		t.Fatalf("kind = %s, want file", r.Kind)
	}
	if !r.Downloadable {
		t.Fatalf("expected downloadable: %s / %s", r.Summary, r.Detail)
	}
	if r.File == nil || !r.File.Segmentable {
		t.Errorf("expected a segmentable probe, got %+v", r.File)
	}
	if r.Filename != "movie.mp4" {
		t.Errorf("filename = %q", r.Filename)
	}
	if !strings.Contains(r.Summary, "connections") {
		t.Errorf("summary should mention connections, got %q", r.Summary)
	}
}

func TestCheckSaysWhenAFileCannotBeSplit(t *testing.T) {
	body := payload(3 << 20)
	srv := noRangeServer(t, body)
	defer srv.Close()

	r := checkURL(t, srv.URL+"/clip.mp4")
	if !r.Downloadable {
		t.Fatal("a non-segmentable file is still downloadable")
	}
	if !strings.Contains(r.Summary, "single connection") {
		t.Errorf("summary should say it cannot be split, got %q", r.Summary)
	}
	if r.Detail == "" {
		t.Error("expected a reason for the single connection")
	}
}

// A playlist served from a path with no extension, as plain text, is the case
// that cannot be identified any way but by reading it.
func TestCheckSniffsAManifestWithNoExtension(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Accept-Ranges", "bytes")
		http.ServeContent(w, r, "", time.Unix(1700000000, 0), strings.NewReader(playlist))
	}))
	defer srv.Close()

	r := checkURL(t, srv.URL+"/api/playlist?id=123")
	if r.Kind != "stream" {
		t.Fatalf("kind = %s, want stream (summary: %s)", r.Kind, r.Summary)
	}
	if !r.Downloadable {
		t.Errorf("expected a downloadable stream, got %s / %s", r.Summary, r.Detail)
	}
}

func TestCheckReportsAnEncryptedStreamPlainly(t *testing.T) {
	playlist := `#EXTM3U
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.test/enc.key"
#EXTINF:4.0,
seg0.ts
#EXT-X-ENDLIST`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		http.ServeContent(w, r, "", time.Unix(1700000000, 0), strings.NewReader(playlist))
	}))
	defer srv.Close()

	r := checkURL(t, srv.URL+"/index.m3u8")
	if r.Kind != "stream" {
		t.Fatalf("kind = %s", r.Kind)
	}
	if r.Downloadable {
		t.Fatal("an encrypted stream must not be reported as downloadable")
	}
	if !strings.Contains(r.Detail, "encrypted") {
		t.Errorf("detail should name encryption, got %q", r.Detail)
	}
}

func TestCheckReportsServerRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	r := checkURL(t, srv.URL+"/private.mp4")
	if r.Downloadable {
		t.Fatal("a refused URL is not downloadable")
	}
	if !strings.Contains(r.Summary, "403") {
		t.Errorf("summary should state the status, got %q", r.Summary)
	}
	// The advice must point at the thing that actually fixes it.
	if !strings.Contains(r.Detail, "cookies") {
		t.Errorf("detail should suggest using the tab's cookies, got %q", r.Detail)
	}
}

func TestCheckRejectsUnusableInput(t *testing.T) {
	mgr := NewManager(nil)
	cases := map[string]string{
		"":                               "enter a URL",
		"   ":                            "enter a URL",
		"example.com/video.mp4":          "http",
		"blob:https://x.test/abc":        "page",
		"data:video/mp4;base64,AAAA":     "only http",
		"file:///C:/Windows/notepad.exe": "only http",
	}
	for input, want := range cases {
		_, err := mgr.Check(context.Background(), input, nil)
		if err == nil {
			t.Errorf("Check(%q) should fail", input)
			continue
		}
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
			t.Errorf("Check(%q) error = %q, want it to mention %q", input, err, want)
		}
	}
}

// A media response must not be sniffed as a manifest just because its type is
// vague; sniffing is only for the genuinely ambiguous case.
func TestCheckDoesNotSniffObviousMedia(t *testing.T) {
	body := payload(2 << 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"v"`)
		http.ServeContent(w, r, "a.mp4", time.Unix(1700000000, 0), bytes.NewReader(body))
	}))
	defer srv.Close()

	r := checkURL(t, srv.URL+"/a.mp4")
	if r.Kind != "file" {
		t.Errorf("kind = %s, want file", r.Kind)
	}
}

func TestCheckListsStreamQualities(t *testing.T) {
	master := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "master") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			http.ServeContent(w, r, "", time.Unix(1700000000, 0), strings.NewReader(master))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		http.ServeContent(w, r, "", time.Unix(1700000000, 0), strings.NewReader(
			"#EXTM3U\n#EXTINF:4.0,\nseg0.ts\n#EXTINF:4.0,\nseg1.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer srv.Close()

	master = fmt.Sprintf(`#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360
%s/low.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080
%s/high.m3u8
`, srv.URL, srv.URL)

	r := checkURL(t, srv.URL+"/master.m3u8")
	if r.Kind != "stream" || !r.Downloadable {
		t.Fatalf("kind = %s downloadable = %v (%s)", r.Kind, r.Downloadable, r.Summary)
	}
	if len(r.Renditions) != 2 {
		t.Fatalf("renditions = %d, want 2", len(r.Renditions))
	}
	if r.Renditions[0].Height != 1080 {
		t.Errorf("best quality should be first, got %dp", r.Renditions[0].Height)
	}
	if !strings.Contains(r.Summary, "2 qualities") {
		t.Errorf("summary = %q", r.Summary)
	}
}
