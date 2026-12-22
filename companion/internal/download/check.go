package download

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/Wisdom-Delali/Internet-Download-Manager/companion/internal/stream"
)

// sniffBytes is how much of a resource is read to tell a playlist from a media
// file. A manifest announces itself in its first line, so this is generous.
const sniffBytes = 2048

// CheckResult answers "can this URL be downloaded, and how?" in a form the
// popup can render without having to understand the difference between a file
// and a manifest.
type CheckResult struct {
	URL      string `json:"url"`
	FinalURL string `json:"finalUrl"`
	// Kind is "file", "stream" or "unknown".
	Kind         string `json:"kind"`
	Downloadable bool   `json:"downloadable"`
	// Summary is a single line stating the verdict.
	Summary string `json:"summary"`
	// Detail explains a refusal, or adds what else is worth knowing.
	Detail      string `json:"detail,omitempty"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType,omitempty"`

	// File is set when Kind is "file".
	File *Probe `json:"file,omitempty"`

	// Stream and Renditions are set when Kind is "stream".
	Stream     *stream.Manifest   `json:"stream,omitempty"`
	Renditions []stream.Rendition `json:"renditions,omitempty"`
	HasFFmpeg  bool               `json:"hasFFmpeg"`
}

// Check works out what a URL is and whether this tool can fetch it.
//
// The resource is probed once for range support, and its opening bytes are
// read when the content type is not conclusive. A manifest states what it is
// on its first line, so sniffing settles the common case of a playlist served
// as octet-stream or plain text from a path with no extension.
func (m *Manager) Check(ctx context.Context, rawURL string, hdr Headers) (*CheckResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("enter a URL to check")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("that is not a URL this tool can read: %w", err)
	}
	if parsed.Scheme == "" {
		return nil, fmt.Errorf("the URL needs to start with http:// or https://")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		if parsed.Scheme == "blob" {
			return nil, fmt.Errorf(
				"a blob: URL names data held inside the page, so there is nothing " +
					"for this tool to fetch. Look for the underlying media or playlist URL instead")
		}
		return nil, fmt.Errorf("%s: URLs cannot be downloaded, only http and https", parsed.Scheme)
	}

	// Reuse any headers already captured for this URL, so a link copied out of
	// a signed-in page behaves the same as one started from the popup list.
	probe, err := m.client.ProbeURL(ctx, rawURL, hdr)
	if err != nil {
		return nil, fmt.Errorf("could not reach that URL: %w", err)
	}

	result := &CheckResult{
		URL:         rawURL,
		FinalURL:    probe.FinalURL,
		Filename:    probe.Filename,
		ContentType: probe.ContentType,
		HasFFmpeg:   HasFFmpeg(),
	}

	// An outright rejection is reported as it stands; nothing else can be
	// determined about a resource the server will not serve.
	if probe.Status >= 400 {
		result.Kind = "unknown"
		result.Summary = fmt.Sprintf("The server refused this URL (HTTP %d)", probe.Status)
		result.Detail = probe.Reason
		if probe.Status == http.StatusForbidden || probe.Status == http.StatusUnauthorized {
			result.Detail = "The server refused the request. If this link came from a " +
				"page you are signed in to, open that page and use the popup's list " +
				"instead, so the tab's cookies are sent with it."
		}
		return result, nil
	}

	if m.looksLikeManifest(ctx, probe, hdr) {
		return m.checkStream(ctx, rawURL, hdr, result)
	}

	result.Kind = "file"
	result.File = probe
	result.Downloadable = true
	if probe.Segmentable {
		result.Summary = fmt.Sprintf("Ready to download \u00b7 %s \u00b7 up to %d connections",
			HumanBytes(probe.Size), MaxConnections)
	} else {
		result.Summary = fmt.Sprintf("Ready to download \u00b7 %s \u00b7 single connection",
			HumanBytes(probe.Size))
		result.Detail = probe.Reason
	}
	if probe.Tried != "" {
		result.Detail = strings.TrimSpace(result.Detail + " Connected " + probe.Tried + ".")
	}
	return result, nil
}

func (m *Manager) checkStream(ctx context.Context, rawURL string, hdr Headers, result *CheckResult) (*CheckResult, error) {
	result.Kind = "stream"

	manifest, err := m.client.ProbeStream(ctx, rawURL, hdr)
	if err != nil {
		result.Summary = "This looks like a stream, but its playlist could not be read"
		result.Detail = err.Error()
		return result, nil
	}
	result.Stream = manifest

	if manifest.Refusal != "" {
		result.Summary = "This stream cannot be downloaded"
		result.Detail = manifest.Refusal
		return result, nil
	}

	playable := manifest.Playable()
	if len(playable) == 0 {
		result.Summary = "This stream offers nothing downloadable"
		return result, nil
	}
	result.Renditions = playable
	result.Downloadable = true

	needsMux := false
	for _, r := range playable {
		if r.AudioID != "" {
			needsMux = true
			break
		}
	}

	best := playable[0]
	result.Summary = fmt.Sprintf("%s stream \u00b7 %d qualities \u00b7 best is %s",
		strings.ToUpper(string(manifest.Kind)), len(playable), best.Label)

	switch {
	case !HasFFmpeg() && needsMux:
		result.Downloadable = false
		result.Detail = "This stream keeps video and audio in separate tracks, " +
			"which needs ffmpeg to combine. Install ffmpeg and check again."
	case !HasFFmpeg():
		result.Detail = "ffmpeg was not found, so this will be saved as raw " +
			"segments rather than MP4."
	}
	return result, nil
}

// looksLikeManifest decides whether to treat a URL as a playlist. The content
// type is trusted when it is specific; otherwise the opening bytes are read,
// because a playlist served as octet-stream from an extensionless path is
// common and cannot be told apart any other way.
func (m *Manager) looksLikeManifest(ctx context.Context, probe *Probe, hdr Headers) bool {
	ct := strings.ToLower(probe.ContentType)
	if strings.Contains(ct, "mpegurl") || strings.Contains(ct, "dash+xml") {
		return true
	}
	// A definite media type settles it the other way.
	if strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") {
		return false
	}

	lower := strings.ToLower(probe.FinalURL)
	if strings.Contains(lower, ".m3u8") || strings.Contains(lower, ".mpd") {
		return true
	}

	// Inconclusive: read the opening bytes and let the content speak.
	head, err := m.client.fetchHead(ctx, probe.FinalURL, hdr, sniffBytes)
	if err != nil {
		return false
	}
	trimmed := strings.TrimSpace(head)
	return strings.HasPrefix(trimmed, "#EXTM3U") ||
		strings.Contains(trimmed, "<MPD")
}

// fetchHead reads at most limit bytes from the start of a resource.
func (c *Client) fetchHead(ctx context.Context, rawURL string, hdr Headers, limit int64) (string, error) {
	req, err := c.newRequest(ctx, rawURL, hdr)
	if err != nil {
		return "", err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", limit-1))
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return "", err
	}
	return string(body), nil
}
