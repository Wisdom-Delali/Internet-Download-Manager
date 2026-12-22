package stream

import (
	"strings"
	"testing"
)

const masterPlaylist = `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="English",LANGUAGE="en",DEFAULT=YES,URI="audio/en.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401e,mp4a.40.2",AUDIO="aac"
low/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2",AUDIO="aac"
high/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aac"
mid/index.m3u8
`

const mediaPlaylistVOD = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:0
#EXTINF:9.009,
seg0.ts
#EXTINF:9.009,
seg1.ts
#EXTINF:3.003,
seg2.ts
#EXT-X-ENDLIST
`

func fetchStub(playlists map[string]string) func(string) (string, error) {
	return func(u string) (string, error) {
		for key, body := range playlists {
			if strings.Contains(u, key) {
				return body, nil
			}
		}
		return mediaPlaylistVOD, nil
	}
}

func TestParseHLSMaster(t *testing.T) {
	m, err := ParseHLS(masterPlaylist, "https://cdn.test/v/master.m3u8", fetchStub(nil))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal != "" {
		t.Fatalf("unexpected refusal: %s", m.Refusal)
	}

	playable := m.Playable()
	if len(playable) != 3 {
		t.Fatalf("expected 3 video renditions, got %d", len(playable))
	}
	// Highest quality must be first so it is the default selection.
	if playable[0].Height != 1080 {
		t.Errorf("expected 1080p first, got %dp", playable[0].Height)
	}
	if playable[2].Height != 360 {
		t.Errorf("expected 360p last, got %dp", playable[2].Height)
	}
	if got := playable[0].Label; got != "1080p \u00b7 5.0 Mbps" {
		t.Errorf("label = %q", got)
	}

	// Each variant names a separate audio track, so it must be video-only and
	// carry a pairing.
	if playable[0].Type != TrackVideo {
		t.Errorf("type = %s, want video", playable[0].Type)
	}
	if playable[0].AudioID == "" {
		t.Error("expected the variant to be paired with an audio rendition")
	}
	audio, ok := m.Rendition(playable[0].AudioID)
	if !ok {
		t.Fatal("the paired audio rendition is missing from the manifest")
	}
	if audio.Type != TrackAudio || audio.Language != "en" {
		t.Errorf("audio rendition = %+v", audio)
	}

	// Segments must be resolved against the variant playlist, not the master.
	if len(playable[0].Segments) != 3 {
		t.Fatalf("expected 3 segments, got %d", len(playable[0].Segments))
	}
	want := "https://cdn.test/v/high/seg0.ts"
	if got := playable[0].Segments[0].URL; got != want {
		t.Errorf("segment URL = %q, want %q", got, want)
	}
	if d := playable[0].Duration; d < 21.0 || d > 21.1 {
		t.Errorf("duration = %v, want about 21.02", d)
	}
	if playable[0].EstimatedBytes <= 0 {
		t.Error("expected a size estimate from bandwidth and duration")
	}
}

func TestParseHLSMediaPlaylistAlone(t *testing.T) {
	m, err := ParseHLS(mediaPlaylistVOD, "https://cdn.test/v/index.m3u8", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal != "" {
		t.Fatalf("unexpected refusal: %s", m.Refusal)
	}
	if len(m.Renditions) != 1 {
		t.Fatalf("expected 1 rendition, got %d", len(m.Renditions))
	}
	r := m.Renditions[0]
	if r.Type != TrackMuxed {
		t.Errorf("a lone media playlist should be muxed, got %s", r.Type)
	}
	if len(r.Segments) != 3 || r.Container != "ts" {
		t.Errorf("segments = %d, container = %s", len(r.Segments), r.Container)
	}
}

// Encryption must be refused, not worked around. These are the forms seen in
// the wild and each must produce a refusal rather than a broken download.
func TestParseHLSRefusesEncryption(t *testing.T) {
	cases := map[string]string{
		"AES-128": `#EXTM3U
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.test/key.bin",IV=0x0
#EXTINF:9.0,
seg0.ts
#EXT-X-ENDLIST`,
		"SAMPLE-AES": `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://key",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:9.0,
seg0.ts
#EXT-X-ENDLIST`,
		"SAMPLE-AES-CTR": `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES-CTR,URI="data:text/plain;base64,AAAA",KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXTINF:9.0,
seg0.ts
#EXT-X-ENDLIST`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			m, err := ParseHLS(body, "https://cdn.test/v/index.m3u8", nil)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if m.Refusal == "" {
				t.Fatal("an encrypted playlist must be refused")
			}
			if len(m.Renditions) != 0 {
				t.Error("a refused manifest must expose no renditions")
			}
			if !strings.Contains(m.Refusal, "encrypted") && !strings.Contains(m.Refusal, "DRM") {
				t.Errorf("refusal should name the cause, got %q", m.Refusal)
			}
		})
	}
}

// METHOD=NONE is the explicit marker for an unencrypted playlist and must not
// be mistaken for encryption.
func TestParseHLSAllowsMethodNone(t *testing.T) {
	body := `#EXTM3U
#EXT-X-KEY:METHOD=NONE
#EXTINF:9.0,
seg0.ts
#EXT-X-ENDLIST`
	m, err := ParseHLS(body, "https://cdn.test/v/index.m3u8", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal != "" {
		t.Fatalf("METHOD=NONE must not be refused, got %q", m.Refusal)
	}
}

func TestParseHLSRefusesLive(t *testing.T) {
	// A live playlist is the same as a VOD one minus EXT-X-ENDLIST.
	body := strings.ReplaceAll(mediaPlaylistVOD, "#EXT-X-ENDLIST\n", "")
	m, err := ParseHLS(body, "https://cdn.test/live/index.m3u8", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal == "" {
		t.Fatal("a live playlist must be refused")
	}
	if !strings.Contains(m.Refusal, "live") {
		t.Errorf("refusal should say it is live, got %q", m.Refusal)
	}
}

func TestParseHLSFragmentedMP4(t *testing.T) {
	body := `#EXTM3U
#EXT-X-MAP:URI="init.mp4"
#EXTINF:4.0,
seg1.m4s
#EXTINF:4.0,
seg2.m4s
#EXT-X-ENDLIST`
	m, err := ParseHLS(body, "https://cdn.test/v/index.m3u8", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	r := m.Renditions[0]
	if r.InitURL != "https://cdn.test/v/init.mp4" {
		t.Errorf("init URL = %q", r.InitURL)
	}
	if r.Container != "mp4" {
		t.Errorf("container = %q, want mp4", r.Container)
	}
	if len(r.Segments) != 2 {
		t.Errorf("segments = %d", len(r.Segments))
	}
}

func TestParseHLSByteRanges(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:4
#EXTINF:9.0,
#EXT-X-BYTERANGE:75232@0
all.ts
#EXTINF:9.0,
#EXT-X-BYTERANGE:82112
all.ts
#EXT-X-ENDLIST`
	m, err := ParseHLS(body, "https://cdn.test/v/index.m3u8", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	segs := m.Renditions[0].Segments
	if len(segs) != 2 {
		t.Fatalf("segments = %d", len(segs))
	}
	if segs[0].ByteRange != "0-75231" {
		t.Errorf("first range = %q, want 0-75231", segs[0].ByteRange)
	}
	// An omitted offset continues from the end of the previous range.
	if segs[1].ByteRange != "75232-157343" {
		t.Errorf("second range = %q, want 75232-157343", segs[1].ByteRange)
	}
}

func TestParseAttributesHandlesQuotedCommas(t *testing.T) {
	attrs := parseAttributes(`BANDWIDTH=5000000,CODECS="avc1.640028,mp4a.40.2",RESOLUTION=1920x1080,AUDIO="aac"`)
	if attrs["CODECS"] != "avc1.640028,mp4a.40.2" {
		t.Errorf("CODECS = %q", attrs["CODECS"])
	}
	if attrs["BANDWIDTH"] != "5000000" {
		t.Errorf("BANDWIDTH = %q", attrs["BANDWIDTH"])
	}
	if attrs["RESOLUTION"] != "1920x1080" {
		t.Errorf("RESOLUTION = %q", attrs["RESOLUTION"])
	}
	if attrs["AUDIO"] != "aac" {
		t.Errorf("AUDIO = %q", attrs["AUDIO"])
	}
}

func TestParseHLSResolvesAbsoluteAndRelativeURIs(t *testing.T) {
	body := `#EXTM3U
#EXTINF:9.0,
https://other.test/abs/seg0.ts
#EXTINF:9.0,
/rooted/seg1.ts
#EXTINF:9.0,
rel/seg2.ts
#EXT-X-ENDLIST`
	m, err := ParseHLS(body, "https://cdn.test/v/deep/index.m3u8", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []string{
		"https://other.test/abs/seg0.ts",
		"https://cdn.test/rooted/seg1.ts",
		"https://cdn.test/v/deep/rel/seg2.ts",
	}
	for i, seg := range m.Renditions[0].Segments {
		if seg.URL != want[i] {
			t.Errorf("segment %d = %q, want %q", i, seg.URL, want[i])
		}
	}
}

// TestSubtitlePlaylistIsRefused covers a real case: a stream's subtitle
// playlist is a valid m3u8 that lists .vtt cues. Offering it as a video
// produced a download that assembled into a file with no audio or video, which
// ffmpeg reported obscurely long after the fact.
func TestSubtitlePlaylistIsRefused(t *testing.T) {
	body := `#EXTM3U
#EXT-X-TARGETDURATION:30
#EXTINF:30.0,
subs-0000.vtt
#EXTINF:30.0,
subs-0001.vtt
#EXT-X-ENDLIST`
	m, err := ParseHLS(body, "https://cdn.test/hls/abc/subtitle/eng-3/index.m3u8", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal == "" {
		t.Fatal("a subtitle playlist must be refused rather than downloaded as video")
	}
	if !strings.Contains(m.Refusal, "subtitles") {
		t.Errorf("refusal should name the cause, got %q", m.Refusal)
	}
	if len(m.Playable()) != 0 {
		t.Error("a refused manifest must offer nothing")
	}
}

// The counterpart: an ordinary media playlist must still be downloadable.
func TestMediaPlaylistWithTsSegmentsIsStillOffered(t *testing.T) {
	m, err := ParseHLS(mediaPlaylistVOD, "https://cdn.test/v/index.m3u8", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal != "" {
		t.Fatalf("unexpected refusal: %s", m.Refusal)
	}
	if len(m.Playable()) != 1 {
		t.Fatalf("expected one playable rendition, got %d", len(m.Playable()))
	}
}
