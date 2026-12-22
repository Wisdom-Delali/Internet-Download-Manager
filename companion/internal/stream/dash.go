package stream

import (
	"encoding/xml"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// DASH documents are described by an MPD. Only the parts needed to enumerate
// segments are modelled; presentation details are ignored.
type mpd struct {
	XMLName                   xml.Name `xml:"MPD"`
	Type                      string   `xml:"type,attr"`
	MediaPresentationDuration string   `xml:"mediaPresentationDuration,attr"`
	BaseURL                   []string `xml:"BaseURL"`
	Periods                   []period `xml:"Period"`
}

type period struct {
	Duration       string          `xml:"duration,attr"`
	BaseURL        []string        `xml:"BaseURL"`
	AdaptationSets []adaptationSet `xml:"AdaptationSet"`
}

type adaptationSet struct {
	MimeType          string              `xml:"mimeType,attr"`
	ContentType       string              `xml:"contentType,attr"`
	Lang              string              `xml:"lang,attr"`
	Codecs            string              `xml:"codecs,attr"`
	Width             int                 `xml:"width,attr"`
	Height            int                 `xml:"height,attr"`
	BaseURL           []string            `xml:"BaseURL"`
	ContentProtection []contentProtection `xml:"ContentProtection"`
	SegmentTemplate   *segmentTemplate    `xml:"SegmentTemplate"`
	SegmentList       *segmentList        `xml:"SegmentList"`
	Representations   []representation    `xml:"Representation"`
}

type contentProtection struct {
	SchemeIDURI string `xml:"schemeIdUri,attr"`
	Value       string `xml:"value,attr"`
}

type representation struct {
	ID                string              `xml:"id,attr"`
	Bandwidth         int                 `xml:"bandwidth,attr"`
	Width             int                 `xml:"width,attr"`
	Height            int                 `xml:"height,attr"`
	Codecs            string              `xml:"codecs,attr"`
	MimeType          string              `xml:"mimeType,attr"`
	BaseURL           []string            `xml:"BaseURL"`
	ContentProtection []contentProtection `xml:"ContentProtection"`
	SegmentTemplate   *segmentTemplate    `xml:"SegmentTemplate"`
	SegmentList       *segmentList        `xml:"SegmentList"`
	SegmentBase       *segmentBase        `xml:"SegmentBase"`
}

type segmentTemplate struct {
	Media          string           `xml:"media,attr"`
	Initialization string           `xml:"initialization,attr"`
	StartNumber    *int             `xml:"startNumber,attr"`
	Duration       int64            `xml:"duration,attr"`
	Timescale      int64            `xml:"timescale,attr"`
	Timeline       *segmentTimeline `xml:"SegmentTimeline"`
}

type segmentTimeline struct {
	Entries []timelineEntry `xml:"S"`
}

type timelineEntry struct {
	T *int64 `xml:"t,attr"`
	D int64  `xml:"d,attr"`
	R int    `xml:"r,attr"`
}

type segmentList struct {
	Duration       int64           `xml:"duration,attr"`
	Timescale      int64           `xml:"timescale,attr"`
	Initialization *initialization `xml:"Initialization"`
	SegmentURLs    []segmentURL    `xml:"SegmentURL"`
}

type initialization struct {
	SourceURL string `xml:"sourceURL,attr"`
	Range     string `xml:"range,attr"`
}

type segmentURL struct {
	Media      string `xml:"media,attr"`
	MediaRange string `xml:"mediaRange,attr"`
}

type segmentBase struct {
	IndexRange     string          `xml:"indexRange,attr"`
	Initialization *initialization `xml:"Initialization"`
}

// ParseDASH reads an MPD. base is the URL it was fetched from; BaseURL
// elements at any level refine it, innermost winning.
func ParseDASH(body, base string) (*Manifest, error) {
	var doc mpd
	if err := xml.Unmarshal([]byte(body), &doc); err != nil {
		return nil, fmt.Errorf("the DASH manifest could not be parsed: %w", err)
	}

	baseURL, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("unusable manifest URL: %w", err)
	}

	m := &Manifest{URL: base, Kind: KindDASH}

	// A dynamic MPD describes a live stream that is still being produced.
	if strings.EqualFold(strings.TrimSpace(doc.Type), "dynamic") {
		m.Live = true
		m.Refusal = "this is a live stream, which has no end to download"
		return m, nil
	}

	mpdBase := applyBaseURLs(baseURL, doc.BaseURL)
	totalDuration := parseISODuration(doc.MediaPresentationDuration)

	index := 0
	for _, p := range doc.Periods {
		periodBase := applyBaseURLs(mpdBase, p.BaseURL)
		periodDuration := parseISODuration(p.Duration)
		if periodDuration <= 0 {
			periodDuration = totalDuration
		}

		for _, as := range p.AdaptationSets {
			if note := protectionRefusal(as.ContentProtection); note != "" {
				m.Refusal = note
				return m, nil
			}
			setBase := applyBaseURLs(periodBase, as.BaseURL)

			for _, rep := range as.Representations {
				if note := protectionRefusal(rep.ContentProtection); note != "" {
					m.Refusal = note
					return m, nil
				}
				repBase := applyBaseURLs(setBase, rep.BaseURL)

				r, err := buildDASHRendition(as, rep, repBase, periodDuration)
				if err != nil {
					// A representation this code cannot address is skipped
					// rather than failing the whole manifest; another
					// representation may still be downloadable.
					continue
				}
				r.ID = fmt.Sprintf("dash-%d", index)
				index++
				m.Renditions = append(m.Renditions, r)
			}
		}
	}

	if len(m.Renditions) == 0 {
		m.Refusal = "no downloadable representations were found in this manifest"
		return m, nil
	}

	pairAudio(m)
	sortRenditionsByQuality(m.Renditions)
	return m, nil
}

// protectionRefusal reports DRM. A ContentProtection element describing only
// common encryption signalling with no scheme is still encryption.
func protectionRefusal(cps []contentProtection) string {
	for _, cp := range cps {
		scheme := strings.ToLower(strings.TrimSpace(cp.SchemeIDURI))
		switch {
		case strings.Contains(scheme, "edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"):
			return "this stream is protected by Widevine DRM and cannot be downloaded"
		case strings.Contains(scheme, "9a04f079-9840-4286-ab92-e65be0885f95"):
			return "this stream is protected by PlayReady DRM and cannot be downloaded"
		case strings.Contains(scheme, "94ce86fb-07ff-4f43-adb8-93d2fa968ca2"):
			return "this stream is protected by FairPlay DRM and cannot be downloaded"
		case scheme != "":
			return "this stream is encrypted and cannot be downloaded"
		}
	}
	return ""
}

func buildDASHRendition(as adaptationSet, rep representation, base *url.URL, periodDuration float64) (Rendition, error) {
	trackType := dashTrackType(firstNonEmpty(rep.MimeType, as.MimeType), as.ContentType)

	r := Rendition{
		Type:      trackType,
		Width:     pickInt(rep.Width, as.Width),
		Height:    pickInt(rep.Height, as.Height),
		Bandwidth: rep.Bandwidth,
		Codecs:    firstNonEmpty(rep.Codecs, as.Codecs),
		Language:  as.Lang,
		Container: "mp4",
	}

	tmpl := rep.SegmentTemplate
	if tmpl == nil {
		tmpl = as.SegmentTemplate
	}
	list := rep.SegmentList
	if list == nil {
		list = as.SegmentList
	}

	switch {
	case tmpl != nil:
		segs, init, err := expandTemplate(tmpl, rep, base, periodDuration)
		if err != nil {
			return r, err
		}
		r.Segments, r.InitURL = segs, init

	case list != nil:
		timescale := list.Timescale
		if timescale <= 0 {
			timescale = 1
		}
		if list.Initialization != nil && list.Initialization.SourceURL != "" {
			r.InitURL = resolve(list.Initialization.SourceURL, base)
			r.InitRange = normaliseRange(list.Initialization.Range)
		}
		for _, su := range list.SegmentURLs {
			if su.Media == "" {
				continue
			}
			r.Segments = append(r.Segments, Segment{
				URL:       resolve(su.Media, base),
				ByteRange: normaliseRange(su.MediaRange),
				Duration:  float64(list.Duration) / float64(timescale),
			})
		}
		if len(r.Segments) == 0 {
			return r, fmt.Errorf("SegmentList contained no segments")
		}

	case rep.SegmentBase != nil || len(rep.BaseURL) > 0:
		// A single self-contained file addressed by byte ranges. The whole
		// file is simply fetched; the index is not needed to do that.
		r.Segments = []Segment{{URL: base.String(), Duration: periodDuration}}

	default:
		return r, fmt.Errorf("representation uses an addressing scheme that is not supported")
	}

	for _, s := range r.Segments {
		r.Duration += s.Duration
	}
	if r.Duration <= 0 {
		r.Duration = periodDuration
	}
	r.EstimatedBytes = estimateBytes(r.Bandwidth, r.Duration)
	r.Label = describeRendition(r.Height, r.Bandwidth, r.Type, r.Language)
	return r, nil
}

// expandTemplate turns a SegmentTemplate into concrete URLs. Two addressing
// modes exist: an explicit SegmentTimeline, or a fixed duration from which the
// segment count is derived.
func expandTemplate(t *segmentTemplate, rep representation, base *url.URL, periodDuration float64) ([]Segment, string, error) {
	if t.Media == "" {
		return nil, "", fmt.Errorf("SegmentTemplate has no media attribute")
	}
	timescale := t.Timescale
	if timescale <= 0 {
		timescale = 1
	}
	start := 1
	if t.StartNumber != nil {
		start = *t.StartNumber
	}

	var init string
	if t.Initialization != "" {
		init = resolve(substitute(t.Initialization, rep, 0, 0), base)
	}

	var segs []Segment

	if t.Timeline != nil && len(t.Timeline.Entries) > 0 {
		number := start
		var time int64
		for _, e := range t.Timeline.Entries {
			if e.T != nil {
				time = *e.T
			}
			// r is the count of *additional* repeats, so the entry describes
			// r+1 segments. A negative r means "until the period ends", which
			// is only meaningful for live content.
			repeats := e.R
			if repeats < 0 {
				if periodDuration <= 0 || e.D <= 0 {
					return nil, "", fmt.Errorf("SegmentTimeline uses an open-ended repeat")
				}
				remaining := periodDuration - float64(time)/float64(timescale)
				repeats = int(remaining/(float64(e.D)/float64(timescale))) - 1
				if repeats < 0 {
					repeats = 0
				}
			}
			for i := 0; i <= repeats; i++ {
				segs = append(segs, Segment{
					URL:      resolve(substitute(t.Media, rep, number, time), base),
					Duration: float64(e.D) / float64(timescale),
				})
				number++
				time += e.D
			}
		}
		return segs, init, nil
	}

	if t.Duration <= 0 {
		return nil, "", fmt.Errorf("SegmentTemplate has neither a timeline nor a duration")
	}
	if periodDuration <= 0 {
		return nil, "", fmt.Errorf("the manifest states no duration, so the segment count is unknown")
	}

	segDuration := float64(t.Duration) / float64(timescale)
	count := int(periodDuration/segDuration + 0.999999)
	if count <= 0 {
		return nil, "", fmt.Errorf("computed a segment count of zero")
	}
	// A guard against a malformed manifest asking for millions of requests.
	if count > 100_000 {
		return nil, "", fmt.Errorf("the manifest implies %d segments, which is beyond what this tool will fetch", count)
	}

	var time int64
	for i := 0; i < count; i++ {
		segs = append(segs, Segment{
			URL:      resolve(substitute(t.Media, rep, start+i, time), base),
			Duration: segDuration,
		})
		time += t.Duration
	}
	return segs, init, nil
}

// identifierRe matches a DASH template identifier with an optional printf
// width, for example $Number%05d$.
var identifierRe = regexp.MustCompile(`\$(Number|Time|RepresentationID|Bandwidth)(%0\d+d)?\$`)

// substitute expands $Number$, $Time$, $RepresentationID$ and $Bandwidth$.
// A literal dollar is written $$ and is restored last so it cannot be mistaken
// for the start of an identifier.
func substitute(pattern string, rep representation, number int, time int64) string {
	const dollarPlaceholder = "\x00DOLLAR\x00"
	out := strings.ReplaceAll(pattern, "$$", dollarPlaceholder)

	out = identifierRe.ReplaceAllStringFunc(out, func(match string) string {
		parts := identifierRe.FindStringSubmatch(match)
		name, format := parts[1], parts[2]
		var value string
		switch name {
		case "Number":
			value = formatNumber(int64(number), format)
		case "Time":
			value = formatNumber(time, format)
		case "Bandwidth":
			value = formatNumber(int64(rep.Bandwidth), format)
		case "RepresentationID":
			value = rep.ID
		}
		return value
	})
	return strings.ReplaceAll(out, dollarPlaceholder, "$")
}

func formatNumber(v int64, format string) string {
	if format == "" {
		return strconv.FormatInt(v, 10)
	}
	return fmt.Sprintf(format, v)
}

// pairAudio links each video representation to an audio one so the two can be
// downloaded together and muxed. DASH almost always separates them.
func pairAudio(m *Manifest) {
	var bestAudio string
	var bestBandwidth int
	for _, r := range m.Renditions {
		if r.Type == TrackAudio && (bestAudio == "" || r.Bandwidth > bestBandwidth) {
			bestAudio, bestBandwidth = r.ID, r.Bandwidth
		}
	}
	if bestAudio == "" {
		return
	}
	for i := range m.Renditions {
		if m.Renditions[i].Type == TrackVideo {
			m.Renditions[i].AudioID = bestAudio
		}
	}
}

func dashTrackType(mimeType, contentType string) TrackType {
	v := strings.ToLower(firstNonEmpty(contentType, mimeType))
	switch {
	case strings.Contains(v, "video"):
		return TrackVideo
	case strings.Contains(v, "audio"):
		return TrackAudio
	default:
		return TrackMuxed
	}
}

// applyBaseURLs folds BaseURL elements into the inherited base, innermost last.
func applyBaseURLs(base *url.URL, values []string) *url.URL {
	out := base
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if ref, err := url.Parse(v); err == nil {
			out = out.ResolveReference(ref)
		}
	}
	return out
}

// normaliseRange converts a DASH "start-end" range into the same form used
// elsewhere, rejecting anything malformed.
func normaliseRange(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	var start, end int64
	if _, err := fmt.Sscanf(v, "%d-%d", &start, &end); err != nil || end < start {
		return ""
	}
	return fmt.Sprintf("%d-%d", start, end)
}

func pickInt(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// isoDurationRe matches the subset of ISO 8601 durations MPDs actually use.
var isoDurationRe = regexp.MustCompile(`^P(?:(\d+)Y)?(?:(\d+)M)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:([\d.]+)S)?)?$`)

// parseISODuration converts PT1H2M3.5S into seconds. Years and months are
// treated as nominal lengths; no MPD in practice uses them for media duration.
func parseISODuration(v string) float64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	m := isoDurationRe.FindStringSubmatch(v)
	if m == nil {
		return 0
	}
	num := func(s string) float64 {
		if s == "" {
			return 0
		}
		f, _ := strconv.ParseFloat(s, 64)
		return f
	}
	return num(m[1])*365*24*3600 +
		num(m[2])*30*24*3600 +
		num(m[3])*24*3600 +
		num(m[4])*3600 +
		num(m[5])*60 +
		num(m[6])
}
