package storage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTranscodeArgsCapDurationWidthAndThreads(t *testing.T) {
	args := strings.Join(transcodeArgs("in.mov", "out.mp4", TranscodeLimits{MaxSeconds: 90, Threads: 2}, nil, true), " ")

	for _, want := range []string{"-t 90", "scale='min(1080,iw)':-2", "-threads 2", "-pix_fmt yuv420p", "-nostdin", "-c:a aac"} {
		if !strings.Contains(args, want) {
			t.Errorf("ffmpeg args %q missing %q", args, want)
		}
	}
	if strings.Contains(args, "-ss") || strings.Contains(args, "filter_complex") {
		t.Errorf("unedited upload must not seek or filter: %q", args)
	}
}

func TestTranscodeLimitsFromEnv(t *testing.T) {
	t.Setenv("CDN_MAX_VIDEO_SECONDS", "60")
	t.Setenv("CDN_TRANSCODE_TIMEOUT_SECONDS", "120")
	t.Setenv("CDN_FFMPEG_THREADS", "nope")
	t.Setenv("CDN_TRANSCODE_WORKERS", "1")

	limits := TranscodeLimitsFromEnv()
	if limits.MaxSeconds != 60 || limits.Timeout != 2*time.Minute {
		t.Fatalf("limits = %+v, want 60s max and 2m timeout", limits)
	}
	if limits.Threads != DefaultTranscodeLimits().Threads {
		t.Fatalf("invalid thread count should fall back to default, got %d", limits.Threads)
	}
	if WorkerCountFromEnv() != 1 {
		t.Fatal("CDN_TRANSCODE_WORKERS not honoured")
	}
}

func TestRecordFailureGivesUpAfterMaxAttempts(t *testing.T) {
	vp := &VideoProcessor{limits: TranscodeLimits{MaxAttempts: 3}, failures: map[string]int{}}

	if vp.recordFailure("a.mp4") || vp.recordFailure("a.mp4") {
		t.Fatal("gave up too early")
	}
	if !vp.recordFailure("a.mp4") {
		t.Fatal("should give up on the third failure")
	}
	if vp.recordFailure("a.mp4") {
		t.Fatal("counter should reset after giving up")
	}
}

// Runs real ffmpeg when it is installed (it is in the CDN image).
func TestTranscodeTrimsAndDownscalesWithRealFfmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "in.mp4")
	gen := exec.Command("ffmpeg", "-nostdin", "-y", "-f", "lavfi", "-i", "testsrc=size=1920x1080:rate=25",
		"-t", "4", "-pix_fmt", "yuv420p", input)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate input: %v\n%s", err, out)
	}

	vp := &VideoProcessor{limits: TranscodeLimits{MaxSeconds: 2, Timeout: time.Minute, Threads: 2}}
	output, err := vp.compressAndConvertVideo(context.Background(), input, nil)
	if err != nil {
		t.Fatalf("transcode: %v", err)
	}
	defer os.Remove(output)

	probe, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width:format=duration", "-of", "default=nw=1:nk=1", output).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	fields := strings.Fields(string(probe))
	width, _ := strconv.Atoi(fields[0])
	duration, _ := strconv.ParseFloat(fields[1], 64)
	if width != 1080 {
		t.Errorf("width = %d, want 1080", width)
	}
	if duration > 2.2 {
		t.Errorf("duration = %.2fs, want trimmed to ~2s", duration)
	}
}

func TestTranscodeRejectsGarbageWithRealFfmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	input := filepath.Join(t.TempDir(), "garbage.mp4")
	if err := os.WriteFile(input, []byte("definitely not a video"), 0o600); err != nil {
		t.Fatal(err)
	}

	vp := &VideoProcessor{limits: TranscodeLimits{MaxSeconds: 2, Timeout: time.Minute, Threads: 1}}
	if _, err := vp.compressAndConvertVideo(context.Background(), input, nil); err == nil {
		t.Fatal("expected ffmpeg to fail on garbage input")
	}
}

// Runs real ffmpeg: a 1s..3s trim of a 4s clip comes out ~2s long.
func TestTranscodeAppliesTrimWithRealFfmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "in.mp4")
	gen := exec.Command("ffmpeg", "-nostdin", "-y", "-f", "lavfi", "-i", "testsrc=size=640x360:rate=25",
		"-t", "4", "-pix_fmt", "yuv420p", input)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate input: %v\n%s", err, out)
	}

	vp := &VideoProcessor{limits: TranscodeLimits{MaxSeconds: 90, Timeout: time.Minute, Threads: 2}}
	output, err := vp.compressAndConvertVideo(context.Background(), input, &Edit{Segments: []Segment{{Start: 1, End: 3}}})
	if err != nil {
		t.Fatalf("transcode: %v", err)
	}
	defer os.Remove(output)

	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "default=nw=1:nk=1", output).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	duration, _ := strconv.ParseFloat(strings.TrimSpace(string(probe)), 64)
	if duration < 1.8 || duration > 2.2 {
		t.Errorf("duration = %.2fs, want ~2s after trimming 1s..3s", duration)
	}
}
