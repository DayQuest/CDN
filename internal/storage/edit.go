package storage

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Segment is one kept part of an upload, in seconds of the original file.
type Segment struct {
	Start float64
	End   float64
}

// Edit is what the user did in the app's cut editor: which parts of the upload
// to keep, in order, and whether to drop the sound.
type Edit struct {
	Segments []Segment
	Mute     bool
}

const (
	// minSegmentSeconds rejects a part so short it can't be a real clip.
	minSegmentSeconds = 0.5
	// maxSegments bounds the ffmpeg filter graph one upload can ask for.
	maxSegments = 20
)

// EditFromMetadata reads the cut the video-service stored as user metadata on
// the raw upload:
//
//	edit-segments: "0.000-3.500,5.000-9.250"  (sorted, non-overlapping)
//	edit-mute:     "true"
//
// It also accepts the older single-range "trim-start" / "trim-end" keys.
// Missing or nonsensical values mean "no edit", never an error: a bad cut
// must not lose the video.
func EditFromMetadata(meta map[string]string) *Edit {
	vals := make(map[string]string, len(meta))
	for k, v := range meta {
		vals[strings.TrimPrefix(strings.ToLower(k), "x-amz-meta-")] = strings.TrimSpace(v)
	}

	edit := &Edit{Mute: vals["edit-mute"] == "true" || vals["edit-mute"] == "1"}
	if raw := vals["edit-segments"]; raw != "" {
		edit.Segments = parseSegments(raw)
	} else if vals["trim-start"] != "" || vals["trim-end"] != "" {
		edit.Segments = parseSegments(vals["trim-start"] + "-" + vals["trim-end"])
	}

	if len(edit.Segments) == 0 && !edit.Mute {
		return nil
	}
	return edit
}

// parseSegments returns nil unless every part is valid: the cut is applied
// whole or not at all.
func parseSegments(raw string) []Segment {
	parts := strings.Split(raw, ",")
	if len(parts) > maxSegments {
		return nil
	}
	segments := make([]Segment, 0, len(parts))
	prevEnd := 0.0
	for i, part := range parts {
		startRaw, endRaw, ok := strings.Cut(strings.TrimSpace(part), "-")
		if !ok {
			return nil
		}
		start, errS := strconv.ParseFloat(strings.TrimSpace(startRaw), 64)
		end, errE := strconv.ParseFloat(strings.TrimSpace(endRaw), 64)
		if errS != nil || errE != nil || start < 0 || end-start < minSegmentSeconds || (i > 0 && start < prevEnd) {
			return nil
		}
		segments = append(segments, Segment{Start: start, End: end})
		prevEnd = end
	}
	return segments
}

const scaleFilter = "scale='min(1080,iw)':-2"

func seconds(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }

// transcodeArgs builds the ffmpeg call: browser-safe H.264/AAC, cut to the
// user's edit when there is one, never longer than maxSeconds, width capped at
// 1080 px (a 4K or oversized input can't blow up CPU and storage), bounded threads.
//
// One kept part uses input seeking (fast). Several parts go through a
// trim+concat filter graph; that path needs to know whether the input has
// sound, since [0:a] on a silent file is an error.
func transcodeArgs(inputPath, outputPath string, limits TranscodeLimits, edit *Edit, hasAudio bool) []string {
	maxDuration := float64(limits.MaxSeconds)
	var segments []Segment
	mute := false
	if edit != nil {
		segments = edit.Segments
		mute = edit.Mute
	}

	args := []string{"-nostdin", "-y"}
	keepAudio := !mute

	if len(segments) <= 1 {
		duration := maxDuration
		if len(segments) == 1 {
			// Input seeking: fast, and frame-accurate because we re-encode anyway.
			args = append(args, "-ss", seconds(segments[0].Start))
			if d := segments[0].End - segments[0].Start; d < duration {
				duration = d
			}
		}
		args = append(args,
			"-i", inputPath,
			"-t", strconv.FormatFloat(duration, 'f', -1, 64),
			"-vf", scaleFilter,
		)
	} else {
		keepAudio = keepAudio && hasAudio
		args = append(args,
			"-i", inputPath,
			"-filter_complex", concatFilter(segments, keepAudio),
			"-map", "[vout]",
		)
		if keepAudio {
			args = append(args, "-map", "[aout]")
		}
		args = append(args, "-t", strconv.FormatFloat(maxDuration, 'f', -1, 64))
	}

	args = append(args,
		"-c:v", "libx264",
		"-pix_fmt", "yuv420p",
		"-preset", "fast",
		"-crf", "23",
		"-threads", strconv.Itoa(limits.Threads),
	)
	if keepAudio {
		args = append(args, "-c:a", "aac", "-b:a", "96k", "-ar", "44100")
	} else {
		args = append(args, "-an")
	}
	return append(args, "-f", "mp4", "-movflags", "+faststart", outputPath)
}

// concatFilter cuts each kept part out of the input and joins them:
//
//	[0:v]trim=...,setpts=PTS-STARTPTS[v0]; ... [v0][a0][v1][a1]concat=n=2:v=1:a=1[vc][aout]; [vc]scale=...[vout]
func concatFilter(segments []Segment, audio bool) string {
	var b strings.Builder
	for i, s := range segments {
		fmt.Fprintf(&b, "[0:v]trim=start=%s:end=%s,setpts=PTS-STARTPTS[v%d];", seconds(s.Start), seconds(s.End), i)
		if audio {
			fmt.Fprintf(&b, "[0:a]atrim=start=%s:end=%s,asetpts=PTS-STARTPTS[a%d];", seconds(s.Start), seconds(s.End), i)
		}
	}
	for i := range segments {
		fmt.Fprintf(&b, "[v%d]", i)
		if audio {
			fmt.Fprintf(&b, "[a%d]", i)
		}
	}
	if audio {
		fmt.Fprintf(&b, "concat=n=%d:v=1:a=1[vc][aout];", len(segments))
	} else {
		fmt.Fprintf(&b, "concat=n=%d:v=1:a=0[vc];", len(segments))
	}
	b.WriteString("[vc]" + scaleFilter + "[vout]")
	return b.String()
}

// hasAudioStream asks ffprobe whether the file has sound. On any probe error
// it answers false: dropping the sound is better than failing the whole video.
func hasAudioStream(ctx context.Context, path string) bool {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a",
		"-show_entries", "stream=index", "-of", "csv=p=0", path).Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
}
