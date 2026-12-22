package stream

import (
	"fmt"
	"strings"
	"testing"
)

const dashTemplate = `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT30S">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="5000000" width="1920" height="1080" codecs="avc1.640028">
        <SegmentTemplate media="v0/seg-$Number%04d$.m4s" initialization="v0/init.mp4" startNumber="1" duration="4000" timescale="1000"/>
      </Representation>
      <Representation id="v1" bandwidth="800000" width="640" height="360" codecs="avc1.4d401e">
        <SegmentTemplate media="v1/seg-$Number$.m4s" initialization="v1/init.mp4" startNumber="1" duration="4000" timescale="1000"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en">
      <Representation id="a0" bandwidth="128000" codecs="mp4a.40.2">
        <SegmentTemplate media="a0/seg-$Number$.m4s" initialization="a0/init.mp4" startNumber="1" duration="4000" timescale="1000"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

func TestParseDASHTemplate(t *testing.T) {
	m, err := ParseDASH(dashTemplate, "https://cdn.test/v/manifest.mpd")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal != "" {
		t.Fatalf("unexpected refusal: %s", m.Refusal)
	}

	playable := m.Playable()
	if len(playable) != 2 {
		t.Fatalf("expected 2 video renditions, got %d", len(playable))
	}
	if playable[0].Height != 1080 {
		t.Errorf("expected 1080p first, got %dp", playable[0].Height)
	}

	// 30 seconds at 4 second segments rounds up to 8.
	if n := len(playable[0].Segments); n != 8 {
		t.Fatalf("segments = %d, want 8", n)
	}
	// $Number%04d$ must be zero padded, and resolved against the manifest.
	want := "https://cdn.test/v/v0/seg-0001.m4s"
	if got := playable[0].Segments[0].URL; got != want {
		t.Errorf("first segment = %q, want %q", got, want)
	}
	if got := playable[0].Segments[7].URL; got != "https://cdn.test/v/v0/seg-0008.m4s" {
		t.Errorf("last segment = %q", got)
	}
	// Unpadded $Number$ on the other representation.
	if got := playable[1].Segments[0].URL; got != "https://cdn.test/v/v1/seg-1.m4s" {
		t.Errorf("unpadded segment = %q", got)
	}
	if playable[0].InitURL != "https://cdn.test/v/v0/init.mp4" {
		t.Errorf("init = %q", playable[0].InitURL)
	}

	// Video must be paired with the audio track for muxing.
	if playable[0].AudioID == "" {
		t.Fatal("video should be paired with an audio rendition")
	}
	audio, ok := m.Rendition(playable[0].AudioID)
	if !ok || audio.Type != TrackAudio {
		t.Fatalf("paired audio missing or wrong type: %+v", audio)
	}
	if audio.Language != "en" {
		t.Errorf("audio language = %q", audio.Language)
	}
}

func TestParseDASHSegmentTimeline(t *testing.T) {
	doc := `<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT20S">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v" bandwidth="1000000" width="1280" height="720">
        <SegmentTemplate media="seg-$Time$.m4s" initialization="init.mp4" timescale="1000">
          <SegmentTimeline>
            <S t="0" d="4000" r="2"/>
            <S d="2000"/>
          </SegmentTimeline>
        </SegmentTemplate>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	m, err := ParseDASH(doc, "https://cdn.test/m.mpd")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal != "" {
		t.Fatalf("refusal: %s", m.Refusal)
	}
	segs := m.Renditions[0].Segments
	// r="2" means two additional repeats, so three segments, plus the last.
	if len(segs) != 4 {
		t.Fatalf("segments = %d, want 4", len(segs))
	}
	wantTimes := []string{"seg-0.m4s", "seg-4000.m4s", "seg-8000.m4s", "seg-12000.m4s"}
	for i, want := range wantTimes {
		if !strings.HasSuffix(segs[i].URL, want) {
			t.Errorf("segment %d = %q, want suffix %q", i, segs[i].URL, want)
		}
	}
	if d := m.Renditions[0].Duration; d < 13.9 || d > 14.1 {
		t.Errorf("duration = %v, want 14", d)
	}
}

func TestParseDASHSegmentList(t *testing.T) {
	doc := `<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT8S">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v" bandwidth="1000000" width="854" height="480">
        <SegmentList duration="4" timescale="1">
          <Initialization sourceURL="init.mp4"/>
          <SegmentURL media="s1.m4s"/>
          <SegmentURL media="s2.m4s"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	m, err := ParseDASH(doc, "https://cdn.test/d/m.mpd")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	r := m.Renditions[0]
	if len(r.Segments) != 2 {
		t.Fatalf("segments = %d", len(r.Segments))
	}
	if r.Segments[0].URL != "https://cdn.test/d/s1.m4s" {
		t.Errorf("segment = %q", r.Segments[0].URL)
	}
	if r.InitURL != "https://cdn.test/d/init.mp4" {
		t.Errorf("init = %q", r.InitURL)
	}
}

func TestParseDASHRefusesDRM(t *testing.T) {
	schemes := map[string]string{
		"Widevine":  "urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed",
		"PlayReady": "urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95",
		"FairPlay":  "urn:uuid:94ce86fb-07ff-4f43-adb8-93d2fa968ca2",
		"generic":   "urn:mpeg:dash:mp4protection:2011",
	}
	for name, scheme := range schemes {
		t.Run(name, func(t *testing.T) {
			doc := fmt.Sprintf(`<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT10S">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <ContentProtection schemeIdUri="%s" value="cenc"/>
      <Representation id="v" bandwidth="1000000" width="1280" height="720">
        <SegmentTemplate media="seg-$Number$.m4s" initialization="init.mp4" duration="2000" timescale="1000"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, scheme)
			m, err := ParseDASH(doc, "https://cdn.test/m.mpd")
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if m.Refusal == "" {
				t.Fatal("a protected manifest must be refused")
			}
			if len(m.Renditions) != 0 {
				t.Error("a refused manifest must expose no renditions")
			}
		})
	}
}

func TestParseDASHRefusesLive(t *testing.T) {
	doc := `<?xml version="1.0"?>
<MPD type="dynamic" availabilityStartTime="2024-01-01T00:00:00Z">
  <Period><AdaptationSet mimeType="video/mp4"/></Period>
</MPD>`
	m, err := ParseDASH(doc, "https://cdn.test/live.mpd")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !m.Live || m.Refusal == "" {
		t.Fatalf("a dynamic MPD must be refused as live: live=%v refusal=%q", m.Live, m.Refusal)
	}
}

func TestParseDASHBaseURLChain(t *testing.T) {
	doc := `<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <BaseURL>https://media.test/root/</BaseURL>
  <Period>
    <BaseURL>period1/</BaseURL>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v" bandwidth="1000" width="640" height="360">
        <BaseURL>rep/</BaseURL>
        <SegmentTemplate media="seg-$Number$.m4s" initialization="init.mp4" duration="4" timescale="1"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	m, err := ParseDASH(doc, "https://cdn.test/orig/m.mpd")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := "https://media.test/root/period1/rep/seg-1.m4s"
	if got := m.Renditions[0].Segments[0].URL; got != want {
		t.Errorf("segment = %q, want %q", got, want)
	}
}

func TestSubstituteTemplateIdentifiers(t *testing.T) {
	rep := representation{ID: "video1", Bandwidth: 128000}
	cases := map[string]string{
		"$RepresentationID$/seg-$Number$.m4s": "video1/seg-7.m4s",
		"seg-$Number%05d$.m4s":                "seg-00007.m4s",
		"$Bandwidth$/t-$Time$.m4s":            "128000/t-1234.m4s",
		"literal$$dollar-$Number$.m4s":        "literal$dollar-7.m4s",
		"nothing-to-replace.m4s":              "nothing-to-replace.m4s",
	}
	for pattern, want := range cases {
		if got := substitute(pattern, rep, 7, 1234); got != want {
			t.Errorf("substitute(%q) = %q, want %q", pattern, got, want)
		}
	}
}

func TestParseISODuration(t *testing.T) {
	cases := map[string]float64{
		"PT30S":       30,
		"PT1M30S":     90,
		"PT1H2M3.5S":  3723.5,
		"PT0S":        0,
		"P1DT1H":      90000,
		"":            0,
		"not-a-value": 0,
	}
	for in, want := range cases {
		if got := parseISODuration(in); got != want {
			t.Errorf("parseISODuration(%q) = %v, want %v", in, got, want)
		}
	}
}

// An open-ended repeat only makes sense for live content and must not silently
// produce a truncated download.
func TestParseDASHRejectsUnboundedTimelineWithoutDuration(t *testing.T) {
	doc := `<?xml version="1.0"?>
<MPD type="static">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v" bandwidth="1000" width="640" height="360">
        <SegmentTemplate media="seg-$Time$.m4s" timescale="1000">
          <SegmentTimeline><S t="0" d="4000" r="-1"/></SegmentTimeline>
        </SegmentTemplate>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	m, err := ParseDASH(doc, "https://cdn.test/m.mpd")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Refusal == "" {
		t.Fatal("expected a refusal when the segment count cannot be determined")
	}
}
