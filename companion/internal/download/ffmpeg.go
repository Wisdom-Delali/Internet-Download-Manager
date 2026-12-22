package download

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	ffmpegOnce sync.Once
	ffmpegPath string
)

// FFmpegPath locates ffmpeg, preferring one already on PATH. Streams are
// downloaded as a sequence of transport-stream or fragmented-MP4 segments;
// ffmpeg is what turns the concatenation into a file that players and editors
// treat as an ordinary MP4. Without it the segments are still saved, just in
// their raw container.
func FFmpegPath() string {
	ffmpegOnce.Do(func() {
		if p, err := exec.LookPath("ffmpeg"); err == nil {
			ffmpegPath = p
			return
		}
		// Common locations for a manual or package-manager install that did
		// not end up on PATH.
		candidates := []string{
			filepath.Join(os.Getenv("ProgramFiles"), "ffmpeg", "bin", "ffmpeg.exe"),
			filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WinGet", "Links", "ffmpeg.exe"),
			filepath.Join(os.Getenv("ProgramData"), "chocolatey", "bin", "ffmpeg.exe"),
		}
		for _, c := range candidates {
			if c == "" {
				continue
			}
			if info, err := os.Stat(c); err == nil && !info.IsDir() {
				ffmpegPath = c
				return
			}
		}
	})
	return ffmpegPath
}

// HasFFmpeg reports whether remuxing to MP4 is possible.
func HasFFmpeg() bool { return FFmpegPath() != "" }

// remux copies the streams of one or two inputs into a single MP4 without
// re-encoding. Re-encoding would take far longer than the download and lose
// quality; every input here is already in a codec MP4 can carry.
//
// When audio is empty the input is assumed to be self contained.
func remux(ctx context.Context, video, audio, dest string) error {
	bin := FFmpegPath()
	if bin == "" {
		return fmt.Errorf("ffmpeg is not installed")
	}

	args := []string{"-hide_banner", "-loglevel", "error", "-y"}
	args = append(args, "-i", video)
	if audio != "" {
		args = append(args, "-i", audio)
	}
	args = append(args, "-c", "copy")
	if audio != "" {
		// Take video from the first input and audio from the second, rather
		// than letting ffmpeg guess when both inputs carry both.
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	}
	// faststart moves the index to the front so the file can be played before
	// it is fully read, which matters for a large download.
	args = append(args, "-movflags", "+faststart", dest)

	// A remux is IO bound and quick, but a corrupt input can make ffmpeg spin.
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 500 {
			detail = detail[:500] + "..."
		}
		if detail == "" {
			detail = err.Error()
		}
		// ffmpeg's own wording for this case names the symptom and not the
		// cause, which sends people looking in the wrong place.
		if strings.Contains(detail, "does not contain any stream") ||
			strings.Contains(detail, "Invalid data found") {
			return fmt.Errorf(
				"the downloaded segments contain no playable audio or video. "+
					"That usually means the stream is encrypted, so the segments "+
					"cannot be read without its key, which this tool does not do. "+
					"(ffmpeg said: %s)", detail)
		}
		return fmt.Errorf("ffmpeg could not assemble the file: %s", detail)
	}
	return nil
}
