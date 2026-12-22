package download

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Headers carries the request headers the extension observed Chrome using for
// this resource. Forwarding them is what makes cookie-gated and Referer-gated
// media work; without them many sources answer 403 to the companion while the
// tab itself loads fine.
type Headers map[string]string

// hopByHop plus headers the transport must own. Forwarding these would either
// corrupt framing or defeat the identity encoding segmented transfers rely on.
var blockedHeaders = map[string]bool{
	"accept-encoding":     true,
	"connection":          true,
	"content-length":      true,
	"host":                true,
	"keep-alive":          true,
	"proxy-authorization": true,
	"proxy-connection":    true,
	"range":               true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"if-range":            true,
}

// Client is the HTTP surface for probing and fetching. One transport is shared
// across all jobs so connections to the same host are pooled rather than
// rebuilt per segment.
type Client struct {
	http *http.Client
}

func NewClient(maxConnsPerHost int) *Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   maxConnsPerHost,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		ForceAttemptHTTP2:     false, // HTTP/1.1 parallel ranges beat one multiplexed H2 conn
	}
	return &Client{
		http: &http.Client{
			Transport: tr,
			// No global timeout: a large download legitimately runs for hours.
			// Stalls are caught by the per-read deadline in the segment worker.
			Timeout: 0,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				return nil
			},
		},
	}
}

// newRequest builds a GET carrying the forwarded headers, minus the ones the
// transport controls. Only http and https are accepted; a blob:, data: or
// file: URL reaching the companion would be a bug in the extension.
func (c *Client) newRequest(ctx context.Context, rawURL string, hdr Headers) (*http.Request, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("unusable URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q: only http and https can be downloaded", u.Scheme)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		if blockedHeaders[strings.ToLower(strings.TrimSpace(k))] {
			continue
		}
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "IDM-Companion/0.1")
	}
	return req, nil
}
