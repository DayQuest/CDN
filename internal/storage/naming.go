package storage

import (
	"path/filepath"
	"strings"
)

// VideoID returns the video's id from an object or request name:
// "abc.mov", "abc.mp4" and "abc" all give "abc".
func VideoID(name string) string {
	base := filepath.Base(name)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// TranscodedKey is where a processed video lives in the videos bucket.
// The worker always outputs H.264 MP4, so the key is "<id>.mp4" whatever the
// upload's original extension was (.mov, .webm, ...).
func TranscodedKey(name string) string {
	return VideoID(name) + ".mp4"
}
