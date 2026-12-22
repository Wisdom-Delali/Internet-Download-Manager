package download

import (
	"context"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// minSegmentSize is the point below which splitting costs more in round trips
// than it saves in throughput.
const minSegmentSize = 1 << 20 // 1 MiB

// Probe is what we learned about a resource before committing to a strategy.
type Probe struct {
	URL         string `json:"url"`
	FinalURL    string `json:"finalUrl"`
	Size        int64  `json:"size"`        // -1 when the server will not say
	Segmentable bool   `json:"segmentable"` // safe to fetch as parallel ranges
	Resumable   bool   `json:"resumable"`   // safe to continue after a pause
	Validator   string `json:"validator"`   // ETag, else Last-Modified, else ""
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Reason      string `json:"reason"` // why segmentation was declined
	Status      int    `json:"status"`
}

var contentRangeRe = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+|\*)$`)

// ProbeURL asks for a single byte and reads the answer rather than trusting
// Accept-Ranges, which is advisory and frequently wrong behind a CDN. A HEAD
// request is avoided because many media hosts refuse it outright.
//
// The three outcomes that matter:
//   - 206 with a parseable Content-Range total: ranges genuinely work.
//   - 200: the server ignored Range and is streaming the whole body. Not
//     segmentable; we abandon the response without draining it.
//   - anything else: treated as not segmentable, with the status reported.
func (c *Client) ProbeURL(ctx context.Context, rawURL string, hdr Headers) (*Probe, error) {
	req, err := c.newRequest(ctx, rawURL, hdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	// The probe never needs the body; closing without draining lets the
	// transport drop the connection instead of pulling down a whole file.
	defer resp.Body.Close()

	p := &Probe{
		URL:         rawURL,
		FinalURL:    resp.Request.URL.String(),
		Size:        -1,
		Status:      resp.StatusCode,
		ContentType: strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]),
		Validator:   validatorOf(resp.Header),
		Filename:    filenameFrom(resp, resp.Request.URL),
	}

	switch {
	case resp.StatusCode == http.StatusPartialContent:
		total, ok := totalFromContentRange(resp.Header.Get("Content-Range"))
		if !ok {
			p.Reason = "server returned 206 without a usable Content-Range total"
			return p, nil
		}
		p.Size = total
		p.Resumable = true
		switch {
		case total < minSegmentSize:
			p.Reason = fmt.Sprintf("resource is %s, below the %s split threshold",
				HumanBytes(total), HumanBytes(minSegmentSize))
		default:
			p.Segmentable = true
		}
		return p, nil

	case resp.StatusCode == http.StatusOK:
		// Range was ignored. Content-Length here describes the whole resource.
		if n, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64); err == nil && n > 0 {
			p.Size = n
		}
		// Accept-Ranges may still let us resume a single stream later even
		// though this particular request was not honoured as a range.
		p.Resumable = strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes")
		p.Reason = "server ignored the Range header and returned the full body"
		return p, nil

	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		p.Reason = "server rejected a 0-0 range request"
		return p, nil

	default:
		p.Reason = fmt.Sprintf("probe returned HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			p.Reason += " (the source likely needs the credentials from the tab)"
		}
		return p, nil
	}
}

func totalFromContentRange(v string) (int64, bool) {
	m := contentRangeRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil || m[3] == "*" {
		return 0, false
	}
	n, err := strconv.ParseInt(m[3], 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// validatorOf prefers a strong ETag. A weak ETag (W/"...") is not usable with
// If-Range, so it is skipped in favour of Last-Modified.
func validatorOf(h http.Header) string {
	if et := strings.TrimSpace(h.Get("ETag")); et != "" && !strings.HasPrefix(et, "W/") {
		return et
	}
	return strings.TrimSpace(h.Get("Last-Modified"))
}

// filenameFrom resolves a name from Content-Disposition, falling back to the
// URL path and finally to a generic name. The result is a bare name; callers
// still sanitise it before touching the filesystem.
func filenameFrom(resp *http.Response, u *url.URL) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			for _, k := range []string{"filename*", "filename"} {
				if v := strings.TrimSpace(params[k]); v != "" {
					return path.Base(strings.ReplaceAll(v, `\`, "/"))
				}
			}
		}
	}
	if u != nil {
		if base := path.Base(u.Path); base != "" && base != "." && base != "/" {
			if unescaped, err := url.PathUnescape(base); err == nil {
				base = unescaped
			}
			return base
		}
	}
	return "download"
}

// HumanBytes renders a byte count for status messages shown to the user.
func HumanBytes(n int64) string {
	if n < 0 {
		return "unknown size"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTP"[exp])
}
