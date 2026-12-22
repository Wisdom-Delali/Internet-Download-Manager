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
	// Tried records which header variant the server actually accepted, so the
	// user can see that credentials or a Referer had to be dropped.
	Tried string `json:"tried,omitempty"`
	// EffectiveHeaders are the headers that worked and that the transfer must
	// reuse. Not sent to the extension: it already knows what it forwarded.
	EffectiveHeaders Headers `json:"-"`
}

var contentRangeRe = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+|\*)$`)

// headerVariant is one attempt at a header set, tried in order until the
// server accepts one.
type headerVariant struct {
	label string
	build func(Headers) Headers
}

// variants are ordered from "exactly what the tab sent" to "nothing
// identifying". Forwarding the tab's headers is what makes gated media work,
// but some of those same headers make other servers refuse: hotlink protection
// rejects a Referer it does not recognise, and a stale Authorization can turn
// an otherwise public file into a 403. Rather than making the user guess, the
// probe backs off one group at a time.
var variants = []headerVariant{
	{"as sent", func(h Headers) Headers { return h }},
	{"without Referer and Origin", func(h Headers) Headers {
		return dropHeaders(h, "referer", "origin")
	}},
	{"without credentials", func(h Headers) Headers {
		return dropHeaders(h, "referer", "origin", "cookie", "authorization",
			"x-csrf-token", "x-xsrf-token")
	}},
}

func dropHeaders(h Headers, names ...string) Headers {
	drop := make(map[string]bool, len(names))
	for _, n := range names {
		drop[n] = true
	}
	out := make(Headers, len(h))
	for k, v := range h {
		if !drop[strings.ToLower(strings.TrimSpace(k))] {
			out[k] = v
		}
	}
	return out
}

// ProbeURL determines how a resource can be fetched.
//
// Support for ranges is proven, not assumed: Accept-Ranges is advisory and
// frequently wrong behind a CDN, so a single byte is requested and the answer
// is read. A HEAD request is avoided because many media hosts refuse it.
//
// When the server rejects the request outright, the probe retries with
// progressively fewer identifying headers before giving up, and reports which
// combination worked.
func (c *Client) ProbeURL(ctx context.Context, rawURL string, hdr Headers) (*Probe, error) {
	var first *Probe
	var firstErr error

	for i, v := range variants {
		attempt := v.build(hdr)
		// Skip a variant that is identical to one already tried.
		if i > 0 && len(attempt) == len(hdr) {
			continue
		}
		p, err := c.probeOnce(ctx, rawURL, attempt)
		if err != nil {
			if first == nil && firstErr == nil {
				firstErr = err
			}
			continue
		}
		if first == nil {
			first = p
		}
		// 401 and 403 are the cases dropping headers can plausibly fix.
		if p.Status != http.StatusForbidden && p.Status != http.StatusUnauthorized {
			p.EffectiveHeaders = attempt
			if i > 0 {
				p.Tried = v.label
			}
			return p, nil
		}
	}

	if first != nil {
		first.EffectiveHeaders = hdr
		return first, nil
	}
	return nil, firstErr
}

func (c *Client) probeOnce(ctx context.Context, rawURL string, hdr Headers) (*Probe, error) {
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
