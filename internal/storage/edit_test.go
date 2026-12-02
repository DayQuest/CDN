package storage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestEditFromMetadata(t *testing.T) {
	cases := []struct {
		name string
		meta map[string]string
		want *Edit
	}{
		{"none", map[string]string{"Content-Type": "video/mp4"}, nil},
		{"segments", map[string]string{"Edit-Segments": "0-2.5,4-9"},
			&Edit{Segments: []Segment{{0, 2.5}, {4, 9}}}},
		{"prefixed + mute", map[string]string{"X-Amz-Meta-Edit-Segments": "1-3", "X-Amz-Meta-Edit-Mute": "true"},
			&Edit{Segments: []Segment{{1, 3}}, Mute: true}},
		{"mute only", map[string]string{"Edit-Mute": "1"}, &Edit{Mute: true}},
		{"legacy trim keys", map[string]string{"Trim-Start": "1.5", "Trim-End": "8"},
			&Edit{Segments: []Segment{{1.5, 8}}}},
		{"overlapping", map[string]string{"Edit-Segments": "0-5,4-9"}, nil},
		{"unsorted", map[string]string{"Edit-Segments": "4-9,0-2"}, nil},
		{"too short part", map[string]string{"Edit-Segments": "0-3,4-4.2"}, nil},
		{"negative", map[string]string{"Edit-Segments": "-1-4"}, nil},
		{"garbage", map[string]string{"Edit-Segments": "abc"}, nil},
		{"bad cut keeps mute", map[string]string{"Edit-Segments": "abc", "Edit-Mute": "true"}, &Edit{Mute: true}},
		{"too many parts", map[string]string{"Edit-Segments": strings.Repeat("0-1,", 20) + "0-1"}, nil},
	}
	for _, c := range cases {
		got := EditFromMetadata(c.meta)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestTranscodeArgsSingleSegmentSeeks(t *testing.T) {
	limits := TranscodeLimits{MaxSeconds: 90, Threads: 2}

	args := strings.Join(transcodeArgs("in.mov", "out.mp4", limits,
		&Edit{Segments: []Segment{{2.5, 12.25}}}, true), " ")
	if !strings.Contains(args, "-ss 2.500 -i in.mov -t 9.75") {
		t.Errorf("single part not applied as input seek + duration: %q", args)
	}

	// A part longer than the cap is still capped.
	args = strings.Join(transcodeArgs("in.mov", "out.mp4", limits, &Edit{Segments: []Segment{{0, 300}}}, true), " ")
	if !strings.Contains(args, "-t 90") {
		t.Errorf("edit must not lift the duration cap: %q", args)
	}
}

func TestTranscodeArgsMultiSegmentConcat(t *testing.T) {
	limits := TranscodeLimits{MaxSeconds: 90, Threads: 2}
	edit := &Edit{Segments: []Segment{{0, 2}, {5, 7.5}}}

	args := strings.Join(transcodeArgs("in.mov", "out.mp4", limits, edit, true), " ")
	for _, want := range []string{
		"[0:v]trim=start=0.000:end=2.000,setpts=PTS-STARTPTS[v0]",
		"[0:a]atrim=start=5.000:end=7.500,asetpts=PTS-STARTPTS[a1]",
		"[v0][a0][v1][a1]concat=n=2:v=1:a=1[vc][aout]",
		"[vc]scale='min(1080,iw)':-2[vout]",
		"-map [vout] -map [aout]",
		"-c:a aac",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q missing %q", args, want)
		}
	}

	// A silent input must not reference [0:a].
	args = strings.Join(transcodeArgs("in.mov", "out.mp4", limits, edit, false), " ")
	if strings.Contains(args, "[0:a]") || !strings.Contains(args, "concat=n=2:v=1:a=0") || !strings.Contains(args, "-an") {
		t.Errorf("silent input handled wrong: %q", args)
	}
}

func TestTranscodeArgsMuteDropsAudio(t *testing.T) {
	limits := TranscodeLimits{MaxSeconds: 90, Threads: 2}
	for _, edit := range []*Edit{{Mute: true}, {Segments: []Segment{{0, 3}}, Mute: true}, {Segments: []Segment{{0, 1}, {2, 3}}, Mute: true}} {
		args := strings.Join(transcodeArgs("in.mov", "out.mp4", limits, edit, true), " ")
		if !strings.Contains(args, "-an") || strings.Contains(args, "-c:a") || strings.Contains(args, "[0:a]") {
			t.Errorf("mute not applied for %+v: %q", edit, args)
		}
	}
}

// Runs real ffmpeg: keeping 0-1s and 2-3s of a 4s clip with sound gives ~2s with
// sound; the same cut muted gives ~2s and no audio stream.
func TestTranscodeConcatAndMuteWithRealFfmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "in.mp4")
	gen := exec.Command("ffmpeg", "-nostdin", "-y",
		"-f", "lavfi", "-i", "testsrc=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440",
		"-t", "4", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", input)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate input: %v\n%s", err, out)
	}
	vp := &VideoProcessor{limits: TranscodeLimits{MaxSeconds: 90, Timeout: time.Minute, Threads: 2}}

	for _, mute := range []bool{false, true} {
		edit := &Edit{Segments: []Segment{{0, 1}, {2, 3}}, Mute: mute}
		output, err := vp.compressAndConvertVideo(context.Background(), input, edit)
		if err != nil {
			t.Fatalf("mute=%v transcode: %v", mute, err)
		}
		defer os.Remove(output)

		probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration",
			"-of", "default=nw=1:nk=1", output).Output()
		if err != nil {
			t.Fatalf("ffprobe: %v", err)
		}
		duration, _ := strconv.ParseFloat(strings.TrimSpace(string(probe)), 64)
		if duration < 1.8 || duration > 2.3 {
			t.Errorf("mute=%v duration = %.2fs, want ~2s", mute, duration)
		}
		if got := hasAudioStream(context.Background(), output); got == mute {
			t.Errorf("mute=%v but output has audio = %v", mute, got)
		}
	}
}
