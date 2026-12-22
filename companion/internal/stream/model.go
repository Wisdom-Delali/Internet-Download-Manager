// Package stream parses HLS and DASH manifests and turns them into an ordered
// list of segments that can be fetched in parallel and reassembled.
//
// The package deliberately refuses more than it accepts. A streaming manifest
// can describe live content, encrypted content, or a structure this code does
// not implement; in every one of those cases it reports why rather than
// producing a file that looks plausible and does not play.
package stream

import (
	"fmt"
	"sort"
)

// Kind distinguishes the two manifest formats.
type Kind string

const (
	KindHLS  Kind = "hls"
	KindDASH Kind = "dash"
)

// TrackType says what a rendition carries. A muxed rendition already contains
// both streams and needs no pairing.
type TrackType string

const (
	TrackMuxed    TrackType = "muxed"
	TrackVideo    TrackType = "video"
	TrackAudio    TrackType = "audio"
	TrackSubtitle TrackType = "subtitle"
)

// Segment is one fetchable piece of a rendition. Order is significant: the
// output is the concatenation of every segment in sequence.
type Segment struct {
	URL string
	// ByteRange, when set, selects part of URL rather than the whole resource.
	// HLS expresses this with EXT-X-BYTERANGE and DASH with SegmentBase.
	ByteRange string
	Duration  float64
}

// Rendition is one downloadable version of the content: a quality level, or a
// single audio track.
type Rendition struct {
	ID        string    `json:"id"`
	Type      TrackType `json:"type"`
	Label     string    `json:"label"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	Bandwidth int       `json:"bandwidth"`
	Codecs    string    `json:"codecs"`
	Language  string    `json:"language,omitempty"`
	// Segments in playback order.
	Segments []Segment `json:"-"`
	// InitURL is the initialisation segment that must precede the others, used
	// by fragmented MP4. Empty for transport-stream output.
	InitURL   string `json:"-"`
	InitRange string `json:"-"`
	// AudioID names a separate audio rendition that must be downloaded
	// alongside this one and muxed in. Empty when the rendition is self
	// contained.
	AudioID string `json:"audioId,omitempty"`
	// Duration is the sum of the segment durations, in seconds.
	Duration float64 `json:"duration"`
	// EstimatedBytes is bandwidth times duration. Manifests rarely state a
	// size, so this is the only figure available before downloading.
	EstimatedBytes int64 `json:"estimatedBytes"`
	// Container is the file extension the segments imply: "ts" or "mp4".
	Container string `json:"container"`
}

// Manifest is a parsed stream.
type Manifest struct {
	URL        string      `json:"url"`
	Kind       Kind        `json:"kind"`
	Live       bool        `json:"live"`
	Renditions []Rendition `json:"renditions"`
	// Refusal explains why this manifest cannot be downloaded. When it is set,
	// Renditions is not usable.
	Refusal string `json:"refusal,omitempty"`
}

// Rendition finds a rendition by id.
func (m *Manifest) Rendition(id string) (*Rendition, bool) {
	for i := range m.Renditions {
		if m.Renditions[i].ID == id {
			return &m.Renditions[i], true
		}
	}
	return nil, false
}

// Playable lists the renditions a user may pick: muxed and video-only ones.
// Audio renditions exist to be paired with a video, not chosen on their own,
// unless the stream has no video at all.
//
// Subtitle tracks are never offered. They are a playlist of text cues, and
// downloading one produces a file with no audio or video in it at all, which
// surfaces much later as an unhelpful failure to assemble.
func (m *Manifest) Playable() []Rendition {
	var out []Rendition
	var audioOnly []Rendition
	for _, r := range m.Renditions {
		switch r.Type {
		case TrackMuxed, TrackVideo:
			out = append(out, r)
		case TrackAudio:
			audioOnly = append(audioOnly, r)
		}
	}
	if len(out) == 0 {
		return audioOnly
	}
	return out
}

// describeRendition builds the label shown in the popup.
func describeRendition(height, bandwidth int, trackType TrackType, lang string) string {
	switch {
	case trackType == TrackAudio:
		if lang != "" {
			return fmt.Sprintf("Audio (%s)%s", lang, bitrateSuffix(bandwidth))
		}
		return "Audio" + bitrateSuffix(bandwidth)
	case height > 0:
		return fmt.Sprintf("%dp%s", height, bitrateSuffix(bandwidth))
	case bandwidth > 0:
		return "Video" + bitrateSuffix(bandwidth)
	default:
		return "Video"
	}
}

func bitrateSuffix(bandwidth int) string {
	if bandwidth <= 0 {
		return ""
	}
	if bandwidth >= 1_000_000 {
		return fmt.Sprintf(" \u00b7 %.1f Mbps", float64(bandwidth)/1_000_000)
	}
	return fmt.Sprintf(" \u00b7 %d kbps", bandwidth/1000)
}

// estimateBytes converts a bitrate and a duration into an approximate size.
func estimateBytes(bandwidth int, duration float64) int64 {
	if bandwidth <= 0 || duration <= 0 {
		return 0
	}
	return int64(float64(bandwidth) / 8 * duration)
}

// sortRenditionsByQuality orders renditions best first, so the popup's default
// selection is the top entry. Audio tracks sort after video regardless of
// bitrate, since they are never the headline choice when video exists.
func sortRenditionsByQuality(rs []Rendition) {
	sort.SliceStable(rs, func(i, j int) bool {
		a, b := rs[i], rs[j]
		if (a.Type == TrackAudio) != (b.Type == TrackAudio) {
			return b.Type == TrackAudio
		}
		if a.Height != b.Height {
			return a.Height > b.Height
		}
		return a.Bandwidth > b.Bandwidth
	})
}
