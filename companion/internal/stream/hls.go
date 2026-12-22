package stream

import (
	"bufio"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// ParseHLS reads an m3u8 playlist. body is the playlist text and base is the
// URL it was fetched from, which every relative URI is resolved against.
//
// Two playlist shapes exist. A master playlist lists variants and carries no
// segments; a media playlist lists the segments of a single rendition. The
// first EXT-X-STREAM-INF tag distinguishes them.
//
// fetchMedia is called to retrieve each variant's media playlist. It may be
// nil, in which case variants are returned without segments, which is enough
// to show the user the available qualities.
func ParseHLS(body, base string, fetchMedia func(url string) (string, error)) (*Manifest, error) {
	baseURL, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("unusable manifest URL: %w", err)
	}

	m := &Manifest{URL: base, Kind: KindHLS}

	if !strings.Contains(body, "#EXT-X-STREAM-INF") {
		// A media playlist on its own: one rendition, already complete.
		r, refusal := parseMediaPlaylist(body, baseURL)
		if refusal != "" {
			m.Refusal = refusal
			return m, nil
		}
		r.ID = "hls-0"
		m.Live = r.live
		if m.Live {
			m.Refusal = "this is a live stream, which has no end to download"
			return m, nil
		}
		if r.subtitles {
			// Downloading this would produce a file with no audio or video in
			// it, which ffmpeg only reports much later and obscurely. Saying so
			// here points at the master playlist, which is what was wanted.
			m.Refusal = "this playlist contains subtitles, not video. " +
				"Pick the stream's main playlist instead"
			return m, nil
		}
		r.Type = TrackMuxed
		r.Label = describeRendition(0, 0, TrackMuxed, "")
		m.Renditions = []Rendition{r.Rendition}
		return m, nil
	}

	variants, media, refusal := parseMasterPlaylist(body, baseURL)
	if refusal != "" {
		m.Refusal = refusal
		return m, nil
	}
	if len(variants) == 0 {
		m.Refusal = "the master playlist listed no variants"
		return m, nil
	}

	// Audio renditions referenced by a group are fetched once each and shared
	// by every variant that names the group.
	audioByGroup := map[string]string{} // group id -> rendition id
	for i := range media {
		alt := &media[i]
		alt.ID = fmt.Sprintf("hls-audio-%d", i)
		if fetchMedia != nil && alt.uri != "" {
			text, err := fetchMedia(alt.uri)
			if err != nil {
				continue
			}
			parsed, ref := parseMediaPlaylist(text, mustParse(alt.uri, baseURL))
			if ref != "" {
				m.Refusal = ref
				return m, nil
			}
			alt.Segments = parsed.Segments
			alt.InitURL = parsed.InitURL
			alt.InitRange = parsed.InitRange
			alt.Duration = parsed.Duration
			alt.Container = parsed.Container
			if parsed.live {
				m.Refusal = "this is a live stream, which has no end to download"
				return m, nil
			}
		}
		alt.Type = TrackAudio
		alt.Label = describeRendition(0, alt.Bandwidth, TrackAudio, alt.Language)
		m.Renditions = append(m.Renditions, alt.Rendition)
		if _, seen := audioByGroup[alt.group]; !seen {
			audioByGroup[alt.group] = alt.ID
		}
	}

	for i := range variants {
		v := &variants[i]
		v.ID = fmt.Sprintf("hls-%d", i)
		if v.audioGroup != "" {
			if audioID, ok := audioByGroup[v.audioGroup]; ok {
				v.AudioID = audioID
				v.Type = TrackVideo
			}
		}
		if v.Type == "" {
			v.Type = TrackMuxed
		}
		v.Label = describeRendition(v.Height, v.Bandwidth, v.Type, "")

		if fetchMedia != nil {
			text, err := fetchMedia(v.uri)
			if err != nil {
				return nil, fmt.Errorf("cannot read the playlist for %s: %w", v.Label, err)
			}
			parsed, ref := parseMediaPlaylist(text, mustParse(v.uri, baseURL))
			if ref != "" {
				m.Refusal = ref
				return m, nil
			}
			if parsed.live {
				m.Refusal = "this is a live stream, which has no end to download"
				return m, nil
			}
			v.Segments = parsed.Segments
			v.InitURL = parsed.InitURL
			v.InitRange = parsed.InitRange
			v.Duration = parsed.Duration
			v.Container = parsed.Container
		}
		v.EstimatedBytes = estimateBytes(v.Bandwidth, v.Duration)
		m.Renditions = append(m.Renditions, v.Rendition)
	}

	// Highest quality first, so the default selection is the top of the list.
	sortRenditionsByQuality(m.Renditions)
	return m, nil
}

// variant carries parse-time fields that do not belong on the public type.
type variant struct {
	Rendition
	uri        string
	audioGroup string
	group      string
	live       bool
}

func parseMasterPlaylist(body string, base *url.URL) (variants []variant, media []variant, refusal string) {
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var pending *variant
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		switch {
		case strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"):
			if note := keyRefusal(line); note != "" {
				return nil, nil, note
			}

		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if !strings.EqualFold(attrs["TYPE"], "AUDIO") {
				// Subtitles and closed captions are not downloaded.
				continue
			}
			uri := attrs["URI"]
			if uri == "" {
				// An audio track with no URI is already inside the variant.
				continue
			}
			media = append(media, variant{
				Rendition: Rendition{
					Language: firstNonEmpty(attrs["LANGUAGE"], attrs["NAME"]),
					Type:     TrackAudio,
				},
				uri:   resolve(uri, base),
				group: attrs["GROUP-ID"],
			})

		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			w, h := parseResolution(attrs["RESOLUTION"])
			bw, _ := strconv.Atoi(firstNonEmpty(attrs["AVERAGE-BANDWIDTH"], attrs["BANDWIDTH"]))
			pending = &variant{
				Rendition: Rendition{
					Width:     w,
					Height:    h,
					Bandwidth: bw,
					Codecs:    attrs["CODECS"],
				},
				audioGroup: attrs["AUDIO"],
			}

		case strings.HasPrefix(line, "#"):
			// Any other tag is not needed at the master level.

		default:
			if pending != nil {
				pending.uri = resolve(line, base)
				variants = append(variants, *pending)
				pending = nil
			}
		}
	}
	return variants, media, ""
}

type mediaPlaylist struct {
	Rendition
	live bool
	// subtitles is set when the segments are text cues rather than media. Such
	// a playlist is a legitimate part of a stream but is not something that can
	// be downloaded as a video.
	subtitles bool
}

// textSegmentExtensions are the segment types that carry subtitles.
var textSegmentExtensions = map[string]bool{
	"vtt": true, "webvtt": true, "srt": true, "ttml": true, "dfxp": true,
}

func parseMediaPlaylist(body string, base *url.URL) (mediaPlaylist, string) {
	var out mediaPlaylist
	out.Container = "ts"
	// Absence of EXT-X-ENDLIST means the playlist is still growing.
	out.live = !strings.Contains(body, "#EXT-X-ENDLIST")

	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var nextDuration float64
	var nextRange string

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		switch {
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			if note := keyRefusal(line); note != "" {
				return out, note
			}

		case strings.HasPrefix(line, "#EXTINF:"):
			value := strings.TrimPrefix(line, "#EXTINF:")
			if comma := strings.Index(value, ","); comma >= 0 {
				value = value[:comma]
			}
			nextDuration, _ = strconv.ParseFloat(strings.TrimSpace(value), 64)

		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			nextRange = parseHLSByteRange(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"), out.Segments)

		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if uri := attrs["URI"]; uri != "" {
				out.InitURL = resolve(uri, base)
				// An initialisation segment means fragmented MP4, not TS.
				out.Container = "mp4"
				if br := attrs["BYTERANGE"]; br != "" {
					out.InitRange = parseHLSByteRange(br, nil)
				}
			}

		case strings.HasPrefix(line, "#"):
			// Other tags carry no information needed to download.

		default:
			seg := Segment{
				URL:       resolve(line, base),
				Duration:  nextDuration,
				ByteRange: nextRange,
			}
			segPath := strings.ToLower(pathOf(seg.URL))
			if strings.Contains(segPath, ".m4s") || strings.HasSuffix(segPath, ".mp4") {
				out.Container = "mp4"
			}
			if dot := strings.LastIndex(segPath, "."); dot >= 0 {
				if textSegmentExtensions[segPath[dot+1:]] {
					out.subtitles = true
				}
			}
			out.Segments = append(out.Segments, seg)
			out.Duration += nextDuration
			nextDuration, nextRange = 0, ""
		}
	}

	if len(out.Segments) == 0 {
		return out, "the playlist contained no segments"
	}
	return out, ""
}

// keyRefusal reports why an EXT-X-KEY line makes the stream undownloadable.
// METHOD=NONE is the explicit "not encrypted" marker and is fine; anything
// else means the segments are encrypted, which this tool does not decrypt.
func keyRefusal(line string) string {
	attrs := parseAttributes(line[strings.Index(line, ":")+1:])
	method := strings.ToUpper(strings.TrimSpace(attrs["METHOD"]))
	switch method {
	case "", "NONE":
		return ""
	case "SAMPLE-AES", "SAMPLE-AES-CTR", "SAMPLE-AES-CENC":
		return "this stream is protected by DRM and cannot be downloaded"
	default:
		return fmt.Sprintf("this stream is encrypted (%s) and cannot be downloaded", method)
	}
}

// parseHLSByteRange converts "length[@offset]" into "start-end". When the
// offset is omitted it continues from the end of the previous segment, which
// is how HLS expresses a run of ranges over one file.
func parseHLSByteRange(value string, prior []Segment) string {
	value = strings.TrimSpace(value)
	var length, offset int64
	var err error

	if at := strings.Index(value, "@"); at >= 0 {
		length, err = strconv.ParseInt(strings.TrimSpace(value[:at]), 10, 64)
		if err != nil {
			return ""
		}
		offset, err = strconv.ParseInt(strings.TrimSpace(value[at+1:]), 10, 64)
		if err != nil {
			return ""
		}
	} else {
		length, err = strconv.ParseInt(value, 10, 64)
		if err != nil {
			return ""
		}
		// Continue from wherever the last range ended.
		for i := len(prior) - 1; i >= 0; i-- {
			if prior[i].ByteRange == "" {
				continue
			}
			var s, e int64
			if _, err := fmt.Sscanf(prior[i].ByteRange, "%d-%d", &s, &e); err == nil {
				offset = e + 1
			}
			break
		}
	}
	if length <= 0 {
		return ""
	}
	return fmt.Sprintf("%d-%d", offset, offset+length-1)
}

// parseAttributes reads an HLS attribute list: comma separated KEY=VALUE pairs
// where a value may be a quoted string containing commas.
func parseAttributes(s string) map[string]string {
	out := map[string]string{}
	var key strings.Builder
	var value strings.Builder
	inKey, inQuotes := true, false

	flush := func() {
		k := strings.TrimSpace(key.String())
		if k != "" {
			out[strings.ToUpper(k)] = strings.TrimSpace(value.String())
		}
		key.Reset()
		value.Reset()
		inKey = true
	}

	for _, r := range s {
		switch {
		case inQuotes:
			if r == '"' {
				inQuotes = false
			} else {
				value.WriteRune(r)
			}
		case r == '"' && !inKey:
			inQuotes = true
		case r == '=' && inKey:
			inKey = false
		case r == ',':
			flush()
		case inKey:
			key.WriteRune(r)
		default:
			value.WriteRune(r)
		}
	}
	flush()
	return out
}

func parseResolution(s string) (int, int) {
	parts := strings.SplitN(strings.TrimSpace(s), "x", 2)
	if len(parts) != 2 {
		return 0, 0
	}
	w, _ := strconv.Atoi(parts[0])
	h, _ := strconv.Atoi(parts[1])
	return w, h
}

func resolve(ref string, base *url.URL) string {
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return ref
	}
	if base == nil {
		return u.String()
	}
	return base.ResolveReference(u).String()
}

func mustParse(raw string, fallback *url.URL) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		return fallback
	}
	return u
}

func pathOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Path
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
