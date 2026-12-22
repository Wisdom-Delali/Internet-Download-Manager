package download

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// StateVersion is bumped whenever the sidecar layout changes incompatibly, so
// a part file written by an older build is discarded rather than misread.
const StateVersion = 1

// PartSuffix is appended to the destination path for the in-progress data file.
// The sidecar adds a further ".json".
const PartSuffix = ".idmpart"

// Segment is one contiguous byte range of the resource. End is inclusive.
// An End of -1 means "to the end of the resource" and is used when the size is
// unknown or the server will not serve ranges, in which case there is exactly
// one segment and it is streamed rather than seeked.
type Segment struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
	Done  int64 `json:"done"`
}

// Remaining reports how many bytes of this segment are still outstanding, or
// -1 when the length is unknown.
func (s Segment) Remaining() int64 {
	if s.End < 0 {
		return -1
	}
	return s.End - s.Start + 1 - s.Done
}

func (s Segment) Complete() bool { return s.End >= 0 && s.Remaining() <= 0 }

// State is the durable record that makes a download resumable across a restart
// of the companion. It is written next to the part file and flushed on every
// pause, on completion of any segment, and periodically while running.
type State struct {
	Version     int       `json:"version"`
	ID          string    `json:"id"`
	URL         string    `json:"url"`
	Dest        string    `json:"dest"`
	Size        int64     `json:"size"`
	Validator   string    `json:"validator"`
	Connections int       `json:"connections"`
	Segments    []Segment `json:"segments"`
	Created     time.Time `json:"created"`
	Updated     time.Time `json:"updated"`
}

func (s *State) PartPath() string  { return s.Dest + PartSuffix }
func (s *State) StatePath() string { return s.Dest + PartSuffix + ".json" }

// Received sums the bytes committed across all segments.
func (s *State) Received() int64 {
	var n int64
	for _, seg := range s.Segments {
		n += seg.Done
	}
	return n
}

// Save writes the sidecar atomically: a temp file in the same directory is
// renamed over the target, so a crash mid-write cannot leave a truncated
// sidecar that would strand an otherwise recoverable part file.
func (s *State) Save() error {
	s.Updated = time.Now()
	body, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	target := s.StatePath()
	tmp, err := os.CreateTemp(filepath.Dir(target), ".idmstate-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Windows will not rename onto an existing file, so clear it first.
	_ = os.Remove(target)
	return os.Rename(tmpName, target)
}

// LoadState reads a sidecar and rejects one whose layout predates this build or
// whose part file has gone missing, since neither can be resumed safely.
func LoadState(statePath string) (*State, error) {
	body, err := os.ReadFile(statePath)
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(body, &s); err != nil {
		return nil, err
	}
	if s.Version != StateVersion {
		return nil, os.ErrInvalid
	}
	if _, err := os.Stat(s.PartPath()); err != nil {
		return nil, err
	}
	return &s, nil
}

// Discard removes both the part file and its sidecar.
func (s *State) Discard() {
	_ = os.Remove(s.PartPath())
	_ = os.Remove(s.StatePath())
}

// PlanSegments divides size into n contiguous ranges. It returns a single
// streaming segment when the size is unknown or ranges are unavailable.
func PlanSegments(size int64, n int, segmentable bool) []Segment {
	if size <= 0 || !segmentable || n < 1 {
		return []Segment{{Start: 0, End: -1}}
	}
	if int64(n) > size {
		n = 1
	}
	segs := make([]Segment, 0, n)
	per := size / int64(n)
	var start int64
	for i := 0; i < n; i++ {
		end := start + per - 1
		if i == n-1 {
			end = size - 1
		}
		segs = append(segs, Segment{Start: start, End: end})
		start = end + 1
	}
	return segs
}
