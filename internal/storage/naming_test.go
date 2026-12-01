package storage

import "testing"

func TestTranscodedKeyIsAlwaysMp4(t *testing.T) {
	cases := map[string]string{
		"abc.mov":        "abc.mp4",
		"abc.MOV":        "abc.mp4",
		"abc.webm":       "abc.mp4",
		"abc.mp4":        "abc.mp4",
		"abc":            "abc.mp4",
		"folder/abc.mov": "abc.mp4",
	}
	for in, want := range cases {
		if got := TranscodedKey(in); got != want {
			t.Errorf("TranscodedKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVideoIDStripsAnyExtension(t *testing.T) {
	for _, in := range []string{"abc", "abc.mp4", "abc.mov", "abc.webm"} {
		if got := VideoID(in); got != "abc" {
			t.Errorf("VideoID(%q) = %q, want abc", in, got)
		}
	}
}
