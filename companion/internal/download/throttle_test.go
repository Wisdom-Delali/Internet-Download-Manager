package download

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"
	"time"
)

var reqRangeRe = regexp.MustCompile(`^bytes=(\d*)-(\d*)$`)

// throttledServer serves Range requests at a bounded byte rate so a test can
// reliably pause mid-transfer. http.ServeContent cannot be used here because it
// writes the whole range as fast as the loopback allows, which on an 8 MiB body
// finishes before a pause can be issued.
//
// etag is served as the validator and participates in If-Range: when the
// supplied etag no longer matches the client's, the full body is returned with
// 200, exactly as a real server does for a changed resource.
func throttledServer(t *testing.T, bodyFor func() ([]byte, string), bytesPerSec int) *httptest.Server {
	t.Helper()
	const chunk = 32 << 10
	delay := time.Duration(float64(chunk) / float64(bytesPerSec) * float64(time.Second))

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, etag := bodyFor()
		total := int64(len(body))
		w.Header().Set("ETag", etag)
		w.Header().Set("Accept-Ranges", "bytes")

		start, end := int64(0), total-1
		partial := false

		if rh := r.Header.Get("Range"); rh != "" {
			// If-Range mismatch means the client's copy is stale: answer with
			// the whole resource and a 200, which the downloader must detect.
			if ir := r.Header.Get("If-Range"); ir != "" && ir != etag {
				w.Header().Set("Content-Length", fmt.Sprint(total))
				w.WriteHeader(http.StatusOK)
				writeSlowly(w, body, chunk, delay)
				return
			}
			if m := reqRangeRe.FindStringSubmatch(rh); m != nil {
				if m[1] != "" {
					start, _ = strconv.ParseInt(m[1], 10, 64)
				}
				if m[2] != "" {
					end, _ = strconv.ParseInt(m[2], 10, 64)
				}
				if start >= total || start > end {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				partial = true
			}
		}

		if partial {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
			w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(total))
			w.WriteHeader(http.StatusOK)
		}
		writeSlowly(w, body[start:end+1], chunk, delay)
	}))
}

// writeSlowly emits the body in chunks, flushing each one so the client sees a
// steady trickle rather than one buffered burst.
func writeSlowly(w http.ResponseWriter, body []byte, chunk int, delay time.Duration) {
	flusher, _ := w.(http.Flusher)
	for off := 0; off < len(body); off += chunk {
		end := off + chunk
		if end > len(body) {
			end = len(body)
		}
		if _, err := w.Write(body[off:end]); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(delay)
	}
}
